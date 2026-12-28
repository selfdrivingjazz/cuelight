package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
)

var _ appaccess.Repository = (*Store)(nil)

// Players choose the consumer from the signed release, not the media editor.
// The live opt-in is a further permission check, never a change of consumer.
const signedAppSQL = `COALESCE(r.payload#>>'{presentation,kind}'='web'
 AND r.payload#>>'{presentation,web,appAccess}'='true'
 AND r.payload#>>'{presentation,web,mediaId}'=a.media_id::text,false)`

// nodeCredentialActiveSQL matches nodes (alias n) that are not revoked and
// still hold an unexpired native or browser credential at $now.
const nodeCredentialActiveSQL = `n.credential_state = 'active' AND (
	EXISTS (SELECT 1 FROM node_credentials c WHERE c.node_id = n.id AND c.revoked_at IS NULL AND c.not_after > %s)
	OR EXISTS (SELECT 1 FROM browser_node_credentials b WHERE b.node_id = n.id AND b.revoked_at IS NULL AND b.expires_at > %s))`

func nodeActiveClause(nowParam string) string {
	return fmt.Sprintf(nodeCredentialActiveSQL, nowParam, nowParam)
}

func (s *Store) CreateAppToken(ctx context.Context, hash []byte, grant appaccess.Grant, now time.Time) error {
	return s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(txCtx, `DELETE FROM app_tokens WHERE expires_at <= $1`, now); err != nil {
			return wrap("prune app tokens", err)
		}
		// Only the player's initial mint may adopt the current binding. Lock
		// the node so PostgreSQL rechecks a renewal after concurrent recovery,
		// which rotates the epoch without changing the assignment.
		var id string
		err := tx.QueryRowContext(txCtx, `INSERT INTO app_tokens (token_hash,node_id,media_id,created_at,expires_at,assignment_id,event_epoch,managed_cache)
			SELECT $1,n.id,a.media_id,$4,$5,a.id,n.event_epoch,$8 FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
			JOIN releases r ON r.id=a.release_id JOIN media m ON m.id=a.media_id
			WHERE n.id=$2 AND a.media_id=$3 AND ($6::bigint=0 OR (n.desired_generation=$6 AND n.event_epoch::text=$7))
			AND m.app_access AND `+signedAppSQL+` AND `+nodeActiveClause("$4")+`
			FOR SHARE OF n RETURNING assignment_id::text`,
			hash, grant.NodeID, grant.MediaID, now, grant.ExpiresAt, grant.Generation, grant.CredentialEpoch, grant.ManagedCache).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return appaccess.ErrForbidden
		}
		if err != nil || grant.Generation != 0 {
			return wrap("create app token", err)
		}
		// A player launch, unlike an in-document renewal, can change the
		// guide bundle without changing the assignment. Forget the previous
		// document's capabilities but keep its sequence fence so a delayed
		// heartbeat cannot reinstate the old phone delivery path.
		_, err = tx.ExecContext(txCtx, `UPDATE node_program_state ps
			SET state='{}', seen_at='-infinity', caused_by=NULL
			FROM assignments a JOIN releases r ON r.id=a.release_id
			WHERE ps.node_id=$1 AND ps.assignment_id=$2 AND a.id=ps.assignment_id AND `+signedCableSQL, grant.NodeID, id)
		if err != nil {
			return wrap("invalidate previous guide report", err)
		}
		// A fresh renderer launch (including after reboot) ends the old
		// document's evidence, even if generation and credentials survived.
		// In-document token renewals returned above.
		_, err = tx.ExecContext(txCtx, `UPDATE playback_intervals SET ended_at=last_seen,outcome='unknown',stop_reason='app_restarted'
 WHERE node_id=$1 AND assignment_id=$2 AND app_program AND ended_at IS NULL`, grant.NodeID, id)
		return wrap("end previous app session", err)
	})
}

func (s *Store) AppGrant(ctx context.Context, hash []byte, now time.Time) (appaccess.Grant, error) {
	var grant appaccess.Grant
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT t.node_id::text, n.name, t.media_id::text, t.expires_at, a.desired_generation, t.event_epoch::text,n.choice_revision,t.managed_cache
		FROM app_tokens t JOIN nodes n ON n.id = t.node_id AND n.event_epoch=t.event_epoch
		JOIN assignments a ON a.id=t.assignment_id AND a.node_id=n.id AND a.desired_generation=n.desired_generation
		WHERE t.token_hash = $1 AND t.expires_at > $2 AND `+nodeActiveClause("$2"), hash, now).Scan(&grant.NodeID, &grant.NodeName, &grant.MediaID, &grant.ExpiresAt, &grant.Generation, &grant.CredentialEpoch, &grant.ChoiceRevision, &grant.ManagedCache)
	if errors.Is(err, sql.ErrNoRows) {
		return appaccess.Grant{}, appaccess.ErrUnauthorized
	}
	return grant, wrap("get app token", err)
}

// NodeAppMedia returns the app-access web media item the node's current
// (highest generation) assignment targets, or "" when the node shows anything
// else or no longer holds a valid credential.
func (s *Store) NodeAppMedia(ctx context.Context, nodeID string, now time.Time) (string, error) {
	var mediaID string
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT m.id::text
		FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
		JOIN releases r ON r.id=a.release_id JOIN media m ON m.id=a.media_id
		WHERE n.id=$1 AND m.app_access AND `+signedAppSQL+` AND `+nodeActiveClause("$2"), nodeID, now).Scan(&mediaID)
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return "", nil
	}
	return mediaID, wrap("get node app media", err)
}
