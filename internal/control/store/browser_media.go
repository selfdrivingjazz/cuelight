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
func (s *Store) LeaseBrowserMedia(ctx context.Context, credentialID string, previous, fresh []byte, now, expires time.Time) (bool, error) {
	var reused bool
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id::text FROM browser_node_credentials
			WHERE id = $1 AND revoked_at IS NULL AND expires_at > $2 FOR UPDATE`, credentialID, now).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return webnode.ErrUnauthorized
		}
		if err != nil {
			return wrap("lock browser credential", err)
		}
		if previous != nil {
			result, err := tx.ExecContext(ctx, `UPDATE browser_media_tokens SET expires_at = $4
				WHERE credential_id = $1 AND token_hash = $2 AND expires_at > $3`, id, previous, now, expires)
			if err != nil {
				return wrap("extend browser media token", err)
			}
			if n, _ := result.RowsAffected(); n == 1 {
				reused = true
				return nil
			}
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
	return reused, err
}

// BrowserMediaNode checks both deadlines and the parent on every request,
// including conditional GETs. The player API then checks the artifact closure.
func (s *Store) BrowserMediaNode(ctx context.Context, hash []byte, now time.Time) (string, error) {
	var id string
	err := s.q(ctx).QueryRowContext(ctx, `SELECT c.node_id::text FROM browser_media_tokens m
		JOIN browser_node_credentials c ON c.id = m.credential_id
		JOIN nodes n ON n.id = c.node_id
		WHERE m.token_hash = $1 AND m.expires_at > $2 AND c.expires_at > $2
		AND c.revoked_at IS NULL AND n.node_class = 'browser' AND n.credential_state = 'active'`, hash, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", webnode.ErrUnauthorized
	}
	return id, wrap("authenticate browser media token", err)
}
