// Package testdb provides isolated PostgreSQL stores for control integration tests.
package testdb

import (
	"crypto/rand"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/selfdrivingjazz/cuelight/internal/control/persistence"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
	"github.com/selfdrivingjazz/cuelight/migrations"
)

// A schema isn't sufficient: a concurrent package dropping the schema that
// installed btree_gist can remove another test's exclusion constraints.
func New(t *testing.T) (*store.Store, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("CUELIGHT_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("needs CUELIGHT_POSTGRES_TEST_DSN")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*config)
	t.Cleanup(func() { admin.Close() })
	name := "cuelight_test_" + strings.ToLower(rand.Text())
	if _, err = admin.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`); err != nil {
			t.Error(err)
		}
	})
	config.Database = name
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { db.Close() })
	if err = persistence.ApplyMigrations(t.Context(), db, migrations.FS); err != nil {
		t.Fatal(err)
	}
	repo, err := store.New(db)
	if err != nil {
		t.Fatal(err)
	}
	return repo, db
}
