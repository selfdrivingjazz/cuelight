// Package transaction carries the outer SQL transaction and its commit actions.
package transaction

import (
	"context"
	"database/sql"
)

type key struct{}
type state struct {
	tx        *sql.Tx
	committed []func()
}

func Current(ctx context.Context) *sql.Tx {
	if s, ok := ctx.Value(key{}).(*state); ok {
		return s.tx
	}
	return nil
}

// Bind is called once, by the transaction owner. Run the returned actions
// only after a successful commit, never on rollback or a failed commit.
func Bind(ctx context.Context, tx *sql.Tx) (context.Context, func()) {
	s := &state{tx: tx}
	return context.WithValue(ctx, key{}, s), func() {
		for _, f := range s.committed {
			f()
		}
	}
}

// AfterCommit runs immediately when the repository already committed its
// own transaction, or queues work on the transaction enclosing the service.
func AfterCommit(ctx context.Context, f func()) {
	if s, ok := ctx.Value(key{}).(*state); ok {
		s.committed = append(s.committed, f)
		return
	}
	f()
}
