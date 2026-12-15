package store

import (
	"context"
	"database/sql"
	"time"
)

// DelegateMCP consumes the nonce before running the call, including on a
// later authorization failure. A restart or a second replica cannot replay it.
func (s *Store) DelegateMCP(ctx context.Context, issuer, subject, name, nonce string, expiry time.Time) (string, error) {
	var actor string
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_nonces WHERE expires_at < now()`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_nonces VALUES($1,$2,$3)`, issuer, nonce, expiry); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO actors(id,name,mcp_issuer,mcp_subject) VALUES(gen_random_uuid(),$1,$2,$3)
 ON CONFLICT(mcp_issuer,mcp_subject) DO UPDATE SET name=excluded.name RETURNING id::text`, name, issuer, subject).Scan(&actor)
	})
	return actor, err
}

// MCPTransaction shares the caller's idempotency transaction when present.
// All domain repositories resolve the same transaction through this context.
func (s *Store) MCPTransaction(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	return s.inTransaction(ctx, fn)
}
