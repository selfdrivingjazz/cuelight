package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

// ExchangeSignals has one consumer: the assigned app, or the renderer when
// the assignment is not an app. A host cannot race its embedded app for work.
func (s *Store) ExchangeSignals(ctx context.Context, node, appMedia string, x signals.Exchange) (*client.Signal, error) {
	var assignment string
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT a.id::text FROM nodes n
 JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 LEFT JOIN media m ON a.media_id=m.id AND m.app_access
 WHERE n.id=$1 AND n.desired_generation=$2 AND COALESCE(m.id::text,'')=$3 AND n.credential_state='active'
 FOR SHARE OF n`, node, x.Generation, appMedia).Scan(&assignment)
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
 AND id=$3 AND expires_at>clock_timestamp() AND result IS NULL RETURNING id,result)
 INSERT INTO audit_events(id,actor_id,node_id,action,result,correlation_id)
 SELECT gen_random_uuid(),e.actor_id,$1,'mcp.signal_ack',e.result||jsonb_build_object('outcome',ack.result),e.correlation_id
 FROM ack JOIN audit_events e ON e.result->>'signalId'=ack.id::text
 WHERE e.action='mcp.node_signal' AND e.result->>'outcome'='ok'`, node, assignment, a.ID, a.Result, a.Status)
			if err != nil {
				return err
			}
		}
		if x.State != nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO node_program_state AS old(node_id,assignment_id,seq,state,caused_by,seen_at)
 VALUES ($1,$2,$3,$4,(SELECT id FROM node_signals WHERE node_id=$1 AND assignment_id=$2
 AND id=NULLIF($5,'')::uuid AND result='accepted' AND expires_at>clock_timestamp()),clock_timestamp())
 ON CONFLICT(node_id) DO UPDATE SET assignment_id=excluded.assignment_id,seq=excluded.seq,
 state=excluded.state,caused_by=excluded.caused_by,seen_at=excluded.seen_at
 WHERE old.assignment_id<>excluded.assignment_id OR old.seq<excluded.seq OR
 (old.seq=excluded.seq AND old.state::text=excluded.state::text AND (excluded.caused_by IS NULL OR old.caused_by=excluded.caused_by))`, node, assignment, x.Seq, x.State, x.CausedBy)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	var cmd client.Signal
	cmd.Generation = x.Generation
	err = signals.Wait(ctx, time.Duration(x.WaitSeconds)*time.Second, func() (bool, error) {
		err := s.q(ctx).QueryRowContext(ctx, `SELECT id::text,type,payload,expires_at FROM node_signals
 WHERE node_id=$1 AND assignment_id=$2 AND result IS NULL AND expires_at>clock_timestamp()`, node, assignment).
			Scan(&cmd.ID, &cmd.Type, &cmd.Payload, &cmd.ExpiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return true, err
	})
	if err != nil {
		return nil, err
	}
	// Revocation, reassignment or a change in app access during a poll must
	// never pass the previous consumer a payload.
	var pending bool
	err = s.q(ctx).QueryRowContext(ctx, `SELECT EXISTS(
 SELECT FROM node_signals WHERE node_id=$1 AND assignment_id=$2 AND id::text=$4 AND result IS NULL AND expires_at>clock_timestamp())
 FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 LEFT JOIN media m ON a.media_id=m.id AND m.app_access
 WHERE n.id=$1 AND a.id=$2 AND COALESCE(m.id::text,'')=$3 AND n.credential_state='active'`, node, assignment, appMedia, cmd.ID).Scan(&pending)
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
 AND NOT EXISTS (SELECT FROM media WHERE id=a.media_id AND app_access) THEN 'unsupported'
 WHEN $3='' THEN 'unknown' WHEN c.expires_at<=clock_timestamp() THEN 'expired' ELSE 'pending' END,
 COALESCE(c.result,''),c.status,r.state,COALESCE(r.seq,0),
 CASE WHEN r.caused_by=c.id AND c.expires_at>clock_timestamp() THEN r.caused_by::text ELSE '' END
 FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 LEFT JOIN node_capability_reports caps ON caps.node_id=n.id
 LEFT JOIN node_signals c ON c.node_id=n.id AND c.assignment_id=a.id
 LEFT JOIN node_program_state r ON r.node_id=n.id AND r.assignment_id=a.id AND r.seen_at>clock_timestamp()-interval '25 seconds'
 WHERE n.id=$1 AND n.desired_generation=$2 AND n.credential_state='active'`, p.NodeID, p.Generation, signalID).
			Scan(&out.Delivery, &result, &status, &state, &out.Seq, &out.CausedBy)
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
