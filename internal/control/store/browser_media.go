package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/webnode"
)

// LeaseBrowserMedia serializes page creation with credential rotation. Keep
// at most eight recent pages per credential, including abandoned reloads.
func (s *Store) LeaseBrowserMedia(ctx context.Context, id string, previous, fresh []byte, clock func() time.Time, ttl time.Duration) (bool, time.Time, error) {
	var reused bool
	var expires time.Time
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var parentExpires time.Time
		err := tx.QueryRowContext(ctx, `SELECT expires_at FROM browser_node_credentials
			WHERE id = $1 AND revoked_at IS NULL FOR UPDATE`, id).Scan(&parentExpires)
		if errors.Is(err, sql.ErrNoRows) {
			return webnode.ErrUnauthorized
		}
		if err != nil {
			return wrap("lock browser credential", err)
		}
		now := clock()
		if !parentExpires.After(now) {
			return webnode.ErrUnauthorized
		}
		if previous != nil {
			err := tx.QueryRowContext(ctx, `SELECT LEAST(expires_at, $4) FROM browser_media_tokens
				WHERE credential_id = $1 AND token_hash = $2 AND expires_at > $3`, id, previous, now, parentExpires).Scan(&expires)
			if err == nil {
				reused = true
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return wrap("read browser media deadline", err)
			}
		}
		expires = now.Add(ttl)
		if parentExpires.Before(expires) {
			expires = parentExpires
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM browser_media_tokens WHERE credential_id = $1
			AND (expires_at <= $2 OR token_hash IN (SELECT token_hash FROM browser_media_tokens
				WHERE credential_id = $1 ORDER BY expires_at DESC OFFSET 7))`, id, now)
		if err != nil {
			return wrap("prune browser media tokens", err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO browser_media_tokens (token_hash, credential_id, expires_at)
			VALUES ($1, $2, $3)`, fresh, id, expires)
		return wrap("create browser media token", err)
	})
	return reused, expires, err
}

// AuthorizeBrowserArtifact is the admission point for each request (including
// ranges and revalidations). An admitted response may finish; later requests
// must satisfy the credential and assignment checks in one fresh snapshot.
func (s *Store) AuthorizeBrowserArtifact(ctx context.Context, hash []byte, mediaGrant bool, digest string, now time.Time) (bool, error) {
	const principal = ` FROM browser_node_credentials c JOIN nodes n ON n.id = c.node_id `
	const active = ` AND c.expires_at > $3 AND c.revoked_at IS NULL
		AND n.node_class = 'browser' AND n.credential_state = 'active'`
	query := `SELECT ` + artifactClosure + principal + `WHERE c.token_hash = $1` + active
	if mediaGrant {
		query = `SELECT ` + artifactClosure + principal + `
			JOIN browser_media_tokens m ON m.credential_id = c.id
			WHERE m.token_hash = $1 AND m.expires_at > $3` + active
	}
	var allowed bool
	err := s.q(ctx).QueryRowContext(ctx, query, hash, digest, now).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, webnode.ErrUnauthorized
	}
	return allowed, wrap("authorize browser artifact", err)
}
