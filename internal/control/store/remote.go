package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
)

var _ remote.PolicyRepository = (*Store)(nil)

// RemotePolicy relies on assignment history holding one row per generation:
// remote input is continuous when every row from since through the node's
// current generation allows it.
func (s *Store) RemotePolicy(ctx context.Context, nodeID string, since int64) (remote.Policy, int64, error) {
	var policy remote.Policy
	var current int64
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT n.desired_generation, bool_and(a.remote_input), bool_or(a.show_qr AND a.desired_generation = n.desired_generation),
		       EXISTS(SELECT FROM node_overrides WHERE node_id=n.id),
		       EXISTS(SELECT FROM assignments a JOIN playback_requests p ON p.assignment_id=a.id
		              JOIN releases r ON r.id=a.release_id
		              WHERE a.node_id=n.id AND a.desired_generation=n.desired_generation AND p.resumed AND `+signedAppSQL+`),
		       EXISTS(SELECT FROM node_signals cmd JOIN assignments a ON a.id=cmd.assignment_id
		              WHERE cmd.node_id=n.id AND cmd.event_epoch=n.event_epoch AND a.desired_generation=n.desired_generation
		                AND cmd.result IS NULL AND cmd.expires_at>statement_timestamp())
		FROM nodes n JOIN assignments a ON a.node_id = n.id AND a.desired_generation BETWEEN $2 AND n.desired_generation
		WHERE n.id = $1
		GROUP BY n.id`, nodeID, since).Scan(&current, &policy.Enabled, &policy.ShowQR, &policy.Override, &policy.ResumedApp, &policy.SignalPending)
	if errors.Is(err, sql.ErrNoRows) {
		return remote.Policy{}, 0, remote.ErrDisabled
	}
	if err != nil {
		return remote.Policy{}, 0, wrap("read remote policy", err)
	}
	policy.ShowQR = policy.ShowQR && policy.Enabled
	return policy, current, nil
}

// CurrentRemotePolicy reads the remote policy of the node's assignment for its
// current desired generation.
func (s *Store) CurrentRemotePolicy(ctx context.Context, nodeID string) (remote.Policy, int64, error) {
	var policy remote.Policy
	var current int64
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT n.desired_generation, a.remote_input, a.remote_input AND a.show_qr
		FROM nodes n JOIN assignments a ON a.node_id = n.id AND a.desired_generation = n.desired_generation
		WHERE n.id = $1`, nodeID).Scan(&current, &policy.Enabled, &policy.ShowQR)
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return remote.Policy{}, 0, remote.ErrDisabled
	}
	if err != nil {
		return remote.Policy{}, 0, wrap("read current remote policy", err)
	}
	return policy, current, nil
}

// A new guide intentionally ignores buffered key presses on launch. Bind the
// tune to the restored assignment instead, in the transaction that restores it.
func (s *Store) ReturnFromPhone(ctx context.Context, node string, generation int64, key string) error {
	id, err := s.newUUID()
	if err != nil {
		return err
	}
	ctx = WithPlayback(ctx, PlaybackRequest{Route: "phone", ID: id})
	return s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		reason := "cleared"
		if key != "" {
			reason = "tuned"
		}
		a, changed, err := s.ClearOverride(ctx, node, generation, "", reason, "")
		if err != nil {
			return err
		}
		if !changed {
			if key == "" {
				return remote.ErrStale
			}
			// ClearOverride retains the node lock in this transaction. While
			// the returning app starts, supersede its previous tune in place.
			var current bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 JOIN playback_requests p ON p.assignment_id=a.id AND p.resumed
 WHERE n.id=$1 AND n.desired_generation=$2)`, node, generation).Scan(&current); err != nil {
				return err
			}
			if !current {
				return remote.ErrStale
			}
			a.DesiredGeneration = generation
		}
		if key == "" {
			return nil
		}
		assignmentID, _, app, err := s.SignalAssignment(ctx, node, a.DesiredGeneration)
		if err != nil {
			return err
		}
		if !app {
			return remote.ErrStale
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at)
 SELECT id,event_epoch,$2,$3,'remote.tune.v1',json_build_object('key',$4::text),clock_timestamp()+interval '45 seconds' FROM nodes WHERE id=$1
 ON CONFLICT(node_id) DO UPDATE SET event_epoch=excluded.event_epoch,assignment_id=excluded.assignment_id,id=excluded.id,type=excluded.type,payload=excluded.payload,expires_at=excluded.expires_at,result=NULL,status=NULL`, node, assignmentID, id, key)
		return err
	})
}
