package composition

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/mcpapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/persistence"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/migrations"
)

func TestMCPRetryUploadAfterAuditRollback(t *testing.T) {
	ctx := t.Context()
	dsn := os.Getenv("CUELIGHT_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("needs CUELIGHT_POSTGRES_TEST_DSN")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*config)
	defer admin.Close()
	schema := "retry_" + strings.ReplaceAll(randomID(), "-", "")
	if _, err = admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	config.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*config)
	defer db.Close()
	if err = persistence.ApplyMigrations(ctx, db, migrations.FS); err != nil {
		t.Fatal(err)
	}
	repo, err := store.New(db)
	if err != nil {
		t.Fatal(err)
	}
	actor := randomID()
	if err = repo.EnsureActor(ctx, actor, "uploader"); err != nil {
		t.Fatal(err)
	}
	authn := auth.NewService(repo, pki.SystemClock(), rand.Reader)
	token, err := authn.Create(ctx, actor, []string{"media_write"})
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := newTemporaryStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cas, err := localcas.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := media.NewService(repo, tmp, cas, contentProbe{}, randomID, media.Limits{MaxUploadBytes: 4096, MaxChunkBytes: 4096, MaxNameBytes: 120, MaxMediaTypeBytes: 120})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := mcpapi.New("test", "", repo, authn, operatorapi.Dependencies{Auth: authn, Media: svc}, media.OperatorDependencies{})
	if err != nil {
		t.Fatal(err)
	}
	type args = map[string]any
	call := func(name string, input args, wantError bool) args {
		t.Helper()
		data, err := json.Marshal(args{"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": args{"name": name, "arguments": input}})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "https://control.example/mcp", bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+token.Secret)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2025-11-25")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.Result.Content) != 1 || reply.Result.IsError != wantError {
			t.Fatalf("%s: %s", name, w.Body.String())
		}
		if wantError {
			return nil
		}
		var result args
		if err = json.Unmarshal([]byte(reply.Result.Content[0].Text), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	var data bytes.Buffer
	if err = png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	id := call("create_upload", args{"body": args{"name": "image.png", "length": data.Len(), "mediaType": "image/png"}, "idempotencyKey": randomID()}, false)["id"].(string)
	chunk := args{"uploadId": id, "uploadOffset": 0, "data": base64.StdEncoding.EncodeToString(data.Bytes())}
	for range 2 {
		if call("append_upload", chunk, false)["uploadOffset"] != float64(data.Len()) {
			t.Fatal("chunk retry changed offset")
		}
	}
	complete := args{"uploadId": id, "idempotencyKey": randomID()}
	if _, err = db.Exec(`ALTER TABLE audit_events ADD CONSTRAINT fail_success CHECK (action <> 'mcp.complete_upload' OR result->>'outcome' <> 'ok') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	call("complete_upload", complete, true)
	if source, err := os.ReadFile(tmp.path(id)); err != nil || !bytes.Equal(source, data.Bytes()) {
		t.Fatalf("lost upload after rollback: %v", err)
	}
	if _, err = db.Exec(`ALTER TABLE audit_events DROP CONSTRAINT fail_success`); err != nil {
		t.Fatal(err)
	}
	asset := call("complete_upload", complete, false)
	if asset["id"] == nil || call("complete_upload", complete, false)["id"] != asset["id"] {
		t.Fatal("completion retry changed asset")
	}
	if _, err = os.Stat(tmp.path(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file after commit: %v", err)
	}
}
