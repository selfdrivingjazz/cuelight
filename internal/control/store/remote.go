package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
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
		       n.choice_revision,
		       EXISTS(SELECT FROM node_program_state ps JOIN assignments a ON a.id=ps.assignment_id
		              WHERE ps.node_id=n.id AND ps.event_epoch=n.event_epoch AND a.desired_generation=n.desired_generation
		                AND ps.state->>'lineupReady'='true' AND ps.seen_at>statement_timestamp()-interval '25 seconds'),
		       EXISTS(SELECT FROM node_overrides WHERE node_id=n.id),
		       EXISTS(SELECT FROM assignments a JOIN releases r ON r.id=a.release_id
		              WHERE a.node_id=n.id AND a.desired_generation=n.desired_generation AND `+signedAppSQL+`),
		       EXISTS(SELECT FROM node_signals cmd JOIN assignments a ON a.id=cmd.assignment_id
		              WHERE cmd.node_id=n.id AND cmd.event_epoch=n.event_epoch AND a.desired_generation=n.desired_generation
		                AND cmd.result IS NULL AND cmd.expires_at>statement_timestamp())
		FROM nodes n JOIN assignments a ON a.node_id = n.id AND a.desired_generation BETWEEN $2 AND n.desired_generation
		WHERE n.id = $1
		GROUP BY n.id`, nodeID, since).Scan(&current, &policy.Enabled, &policy.ShowQR, &policy.ChoiceRevision, &policy.LineupReady, &policy.Override, &policy.SignedApp, &policy.SignalPending)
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
		SELECT n.desired_generation, a.remote_input, a.remote_input AND a.show_qr, n.choice_revision
		FROM nodes n JOIN assignments a ON a.node_id = n.id AND a.desired_generation = n.desired_generation
		WHERE n.id = $1`, nodeID).Scan(&current, &policy.Enabled, &policy.ShowQR, &policy.ChoiceRevision)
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
func (s *Store) PhoneChoice(ctx context.Context, node string, generation, revision int64, key string, durable bool) error {
	if !durable {
		err := s.AdvanceChoice(ctx, node, generation, revision)
		if errors.Is(err, signals.ErrStale) {
			return remote.ErrStale
		}
		return err
	}
	id, err := s.newUUID()
	if err != nil {
		return err
	}
	ctx = WithPlayback(ctx, PlaybackRequest{Route: "phone", ID: id, ExpectedChoiceRevision: &revision})
	return s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Back always restores. Channel keys target the displayed signed
		// guide, or restore its base first if a direct item interrupted it.
		assignmentID, _, app, err := s.SignalAssignment(ctx, node, generation)
		if err != nil {
			return err
		}
		if key != "" && app {
			if err := s.AdvanceChoice(ctx, node, generation, revision); err != nil {
				if errors.Is(err, signals.ErrStale) {
					return remote.ErrStale
				}
				return err
			}
		} else {
			reason := "cleared"
			if key != "" {
				reason = "tuned"
			}
			a, changed, err := s.ClearOverride(ctx, node, generation, "", reason, "")
			if errors.Is(err, assignment.ErrGenerationConflict) || (err == nil && !changed) {
				return remote.ErrStale
			}
			if err != nil || key == "" {
				return err
			}
			assignmentID, _, app, err = s.SignalAssignment(ctx, node, a.DesiredGeneration)
			if err != nil {
				return err
			}
			if !app {
				return remote.ErrStale
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at)
 SELECT id,event_epoch,$2,$3,'remote.tune.v1',json_build_object('key',$4::text),clock_timestamp()+interval '45 seconds' FROM nodes WHERE id=$1
 ON CONFLICT(node_id) DO UPDATE SET event_epoch=excluded.event_epoch,assignment_id=excluded.assignment_id,id=excluded.id,type=excluded.type,payload=excluded.payload,expires_at=excluded.expires_at,result=NULL,status=NULL`, node, assignmentID, id, key)
		return err
	})
}
