package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

// AdvanceChoice is the same-generation counterpart of insertAssignment.
// A local choice withdraws the unconsumed command it superseded atomically.
// Comparing both numbers prevents a delayed action from following a restart,
// another tune or an interruption replacement.
// If the signed app itself is temporary, keep its exact release and grant
// alive: reassigning would reload the guide before the local choice applies.
// An anonymous app/phone cannot discard another actor's placements or promote
// a non-app assignment. The original request stays in the rate/audit ledger.
func (s *Store) AdvanceChoice(ctx context.Context, node string, generation, expected int64) error {
	var next int64
	err := s.q(ctx).QueryRowContext(ctx, `WITH choice AS (
 UPDATE nodes n SET choice_revision=choice_revision+1
 WHERE n.id=$1 AND n.desired_generation=$2 AND n.choice_revision=$3 AND n.credential_state='active'
 AND (NOT EXISTS(SELECT FROM node_overrides WHERE node_id=n.id) OR (
   EXISTS(SELECT FROM node_overrides o JOIN assignments a ON a.id=o.assignment_id
          JOIN releases r ON r.id=a.release_id JOIN media m ON m.id=a.media_id
          WHERE o.node_id=n.id AND a.desired_generation=n.desired_generation AND m.app_access AND `+signedCableSQL+`
          FOR SHARE OF m)
   AND NOT EXISTS(SELECT FROM node_placements WHERE node_id=n.id AND expires_at>clock_timestamp())))
 RETURNING id,choice_revision
), promoted AS (
 DELETE FROM node_overrides o USING choice c WHERE o.node_id=c.id
), withdrawn AS (
 DELETE FROM node_signals cmd USING choice c WHERE cmd.node_id=c.id AND cmd.result IS NULL
 AND cmd.type IN ('remote.tune.v1','cable.tune.v1')
)
SELECT choice_revision FROM choice`, node, generation, expected).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return signals.ErrStale
	}
	return err
}

func (s *Store) AppChoice(ctx context.Context, grant appaccess.Grant, expected int64, authorized func(context.Context) bool) error {
	return s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := s.AdvanceChoice(ctx, grant.NodeID, grant.Generation, expected); err != nil {
			return err
		}
		if !authorized(ctx) {
			return appaccess.ErrUnauthorized
		}
		return nil
	})
}

// SignalAssignment reads the program after the caller has locked the node.
func (s *Store) SignalAssignment(ctx context.Context, node string, generation int64) (assignment, media string, app bool, err error) {
	err = s.q(ctx).QueryRowContext(ctx, `SELECT a.id::text,coalesce(a.media_id::text,''),`+signedAppSQL+`
 FROM assignments a JOIN releases r ON r.id=a.release_id WHERE a.node_id=$1 AND a.desired_generation=$2`,
		node, generation).Scan(&assignment, &media, &app)
	return
}

// ExchangeSignals has one consumer: the assigned app, or the renderer when
// the assignment is not an app. A host cannot race its embedded app for work.
func (s *Store) ExchangeSignals(ctx context.Context, node, appMedia string, x signals.Exchange, authorized func(context.Context) bool) (*client.Signal, error) {
	var assignment, epoch string
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT a.id::text,n.event_epoch::text FROM nodes n
 JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 JOIN releases r ON r.id=a.release_id
 WHERE n.id=$1 AND n.desired_generation=$2 AND n.credential_state='active'
 AND CASE WHEN `+signedAppSQL+` THEN a.media_id::text ELSE '' END=$3
 FOR SHARE OF n`, node, x.Generation, appMedia).Scan(&assignment, &epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return signals.ErrStale
		}
		if err != nil {
			return err
		}
		if a := x.Ack; a != nil {
			// The first on-time receipt is final. Never put program data in audit.
			_, err = tx.ExecContext(ctx, `WITH ack AS (
 UPDATE node_signals SET result=$4,status=$5 WHERE node_id=$1 AND assignment_id=$2
 AND id=$3 AND event_epoch=$6 AND expires_at>clock_timestamp() AND result IS NULL RETURNING id,result)
 INSERT INTO audit_events(id,actor_id,node_id,action,result,correlation_id)
 SELECT gen_random_uuid(),e.actor_id,$1,'mcp.signal_ack',e.result||jsonb_build_object('outcome',ack.result),e.correlation_id
 FROM ack JOIN audit_events e ON e.result->>'signalId'=ack.id::text
 WHERE e.action='mcp.node_signal' AND e.result->>'outcome'='ok'`, node, assignment, a.ID, a.Result, a.Status, epoch)
			if err != nil {
				return err
			}
		}
		if x.State != nil {
			var seen time.Time
			var cause *string
			err = tx.QueryRowContext(ctx, `INSERT INTO node_program_state AS old(node_id,assignment_id,seq,state,caused_by,seen_at,event_epoch)
 VALUES ($1,$2,$3,$4,(SELECT id FROM node_signals WHERE node_id=$1 AND assignment_id=$2 AND event_epoch=$6
 AND id=NULLIF($5,'')::uuid AND result='accepted' AND expires_at>clock_timestamp()),clock_timestamp(),$6)
 ON CONFLICT(node_id) DO UPDATE SET assignment_id=excluded.assignment_id,seq=excluded.seq,event_epoch=excluded.event_epoch,
 state=excluded.state,caused_by=excluded.caused_by,seen_at=excluded.seen_at
 WHERE old.event_epoch<>excluded.event_epoch OR old.assignment_id<>excluded.assignment_id OR old.seq<excluded.seq OR
 (old.seq=excluded.seq AND old.state::text=excluded.state::text AND (excluded.caused_by IS NULL OR old.caused_by=excluded.caused_by))
 RETURNING clock_timestamp(),CASE WHEN caused_by IS DISTINCT FROM last_play_signal THEN caused_by::text END`, node, assignment, x.Seq, x.State, x.CausedBy, epoch).Scan(&seen, &cause)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil && appMedia != "" {
				if err := observeProgram(ctx, tx, node, assignment, epoch, appMedia, x.State, seen, cause); err != nil {
					return err
				}
			}
		}
		// Body upload and row locks can outlive a credential. Authenticate in
		// this transaction after any waits, rolling back the receipt and state
		// together. The handler checks again before returning a polled signal.
		if (x.State != nil || x.Ack != nil) && !authorized(ctx) {
			return appaccess.ErrUnauthorized
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var cmd client.Signal
	cmd.Generation = x.Generation
	err = signals.Wait(ctx, time.Duration(x.WaitSeconds)*time.Second, func() (bool, error) {
		err := s.q(ctx).QueryRowContext(ctx, `SELECT id::text,type,payload,expires_at FROM node_signals
 WHERE node_id=$1 AND assignment_id=$2 AND event_epoch=$3 AND result IS NULL AND expires_at>clock_timestamp()`, node, assignment, epoch).
			Scan(&cmd.ID, &cmd.Type, &cmd.Payload, &cmd.ExpiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return true, err
	})
	if err != nil {
		return nil, err
	}
	// Recovery can replace the credential holder without a new assignment.
	var pending bool
	err = s.q(ctx).QueryRowContext(ctx, `SELECT EXISTS(
 SELECT FROM node_signals WHERE node_id=$1 AND assignment_id=$2 AND event_epoch=$3 AND id::text=$4 AND result IS NULL AND expires_at>clock_timestamp()),n.choice_revision
 FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 WHERE n.id=$1 AND a.id=$2 AND n.event_epoch=$3 AND n.credential_state='active'`, node, assignment, epoch, cmd.ID).Scan(&pending, &cmd.ChoiceRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, signals.ErrStale
	}
	if err != nil {
		return nil, err
	}
	if !pending {
		return nil, nil
	}
	return &cmd, nil
}

// ProgramState never follows a different assignment while the caller waits.
// Report freshness is measured at control, not by the program's clock.
func (s *Store) ProgramState(ctx context.Context, p signals.Program, signalID string, afterSeq int64, wait time.Duration) (signals.Snapshot, error) {
	out := signals.Snapshot{Program: p, SignalID: signalID}
	err := signals.Wait(ctx, wait, func() (bool, error) {
		var status, state []byte
		var result string
		err := s.q(ctx).QueryRowContext(ctx, `SELECT CASE
 WHEN $3<>'' AND (c.id IS NULL OR c.id::text<>$3) THEN 'superseded'
 WHEN $3<>'' AND c.result IS NOT NULL THEN c.result
 WHEN caps.node_id IS NOT NULL AND NOT coalesce((caps.report->'features') ? 'signals-v1',false)
 AND NOT `+signedAppSQL+` THEN 'unsupported'
 WHEN $3='' THEN 'unknown' WHEN c.expires_at<=clock_timestamp() THEN 'expired' ELSE 'pending' END,
 COALESCE(c.result,''),c.status,s.state,COALESCE(s.seq,0),n.choice_revision,
 CASE WHEN s.caused_by=c.id AND c.expires_at>clock_timestamp() THEN s.caused_by::text ELSE '' END
 FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 JOIN releases r ON r.id=a.release_id
 LEFT JOIN node_capability_reports caps ON caps.node_id=n.id
 LEFT JOIN node_signals c ON c.node_id=n.id AND c.assignment_id=a.id AND c.event_epoch=n.event_epoch
 LEFT JOIN node_program_state s ON s.node_id=n.id AND s.assignment_id=a.id AND s.event_epoch=n.event_epoch AND s.seen_at>clock_timestamp()-$4*interval '1 second'
 WHERE n.id=$1 AND n.desired_generation=$2 AND n.credential_state='active'`, p.NodeID, p.Generation, signalID, programFreshness.Seconds()).
			Scan(&out.Delivery, &result, &status, &state, &out.Seq, &out.ChoiceRevision, &out.CausedBy)
		if errors.Is(err, sql.ErrNoRows) {
			return true, signals.ErrStale
		}
		if err != nil {
			return true, err
		}
		out.State, out.Ack = state, nil
		if signalID != "" && result != "" && out.Delivery == result {
			out.Ack = &client.SignalAck{ID: signalID, Result: result, Status: status}
		}
		if afterSeq >= 0 && (out.Delivery == "accepted" || out.Delivery == "unknown") {
			return out.Seq > afterSeq, nil
		}
		return out.Delivery != "pending", nil
	})
	return out, err
}
