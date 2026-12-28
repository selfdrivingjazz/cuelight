package store

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

func TestCachePolicyInheritanceClearAndAllowed(t *testing.T) {
	repository, db := newPostgresTestStore(t)
	ctx := context.Background()
	const actor, node = "00000000-0000-4000-8000-000000000071", "00000000-0000-4000-8000-000000000072"
	if err := repository.EnsureActor(ctx, actor, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO nodes (id, name, credential_state, event_epoch) VALUES ($1, 'tv', 'active', $1)`, node); err != nil {
		t.Fatal(err)
	}
	handler := operatorapi.NewHandler(operatorapi.Dependencies{Auth: cacheTestAuth(actor), Nodes: NewOperatorAdapter(repository)})
	call := func(method, path, body string, status int) operatorapi.NodeCache {
		t.Helper()
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s %s = %d %s", method, path, response.Code, response.Body)
		}
		var value operatorapi.NodeCache
		if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	path := "/nodes/" + node + "/cache"

	if got := call(http.MethodGet, path, "", 200); got.Report != nil || got.Policy != protocol.DefaultCachePolicy() {
		t.Fatalf("never reported = %+v", got)
	}
	call(http.MethodPut, "/cache-policy", `{"enabled":true,"maxBytes":100,"minFreeBytes":10,"backgroundBytesPerSec":5}`, 200)
	call(http.MethodPut, "/cache-policy", `{"enabled":true}`, 400)
	call(http.MethodPut, path, `{"maxBytes":0}`, 400)
	for _, features := range []string{`[]`, `["managed-cache-v2"]`} {
		if _, err := db.ExecContext(ctx, `INSERT INTO node_capability_reports(node_id,report,updated_at) VALUES($1,jsonb_build_object('features',$2::jsonb),now())
			ON CONFLICT(node_id) DO UPDATE SET report=EXCLUDED.report`, node, features); err != nil {
			t.Fatal(err)
		}
		if got := call(http.MethodGet, path, "", 200); got.Supported == nil || *got.Supported != (features != `[]`) {
			t.Fatalf("wrong cache support for %s: %+v", features, got)
		}
	}
	got := call(http.MethodPut, path, `{"enabled":false,"maxBytes":50}`, 200)
	if want := (protocol.CachePolicy{MaxBytes: 50, MinFreeBytes: 10, BackgroundBytesPerSec: 5}); got.Policy != want {
		t.Fatalf("override = %+v", got.Policy)
	}
	if allowed, err := repository.CacheAllowed(ctx, node, time.Minute); err != nil || allowed {
		t.Fatalf("off screen allowed = %v %v", allowed, err)
	}
	call(http.MethodPut, path, `{}`, 200)
	if allowed, err := repository.CacheAllowed(ctx, node, time.Minute); err != nil || allowed {
		t.Fatalf("never reported screen allowed = %v %v", allowed, err)
	}

	if got := call(http.MethodPost, path+"/clear", "", 202); !got.ClearPending {
		t.Fatal("clear is not pending before the screen syncs")
	}
	policy, err := repository.SyncCache(ctx, node, protocol.CacheReport{UsedBytes: 7})
	if err != nil || policy.ClearID == "" || policy.MaxBytes != 100 {
		t.Fatalf("sync = %+v %v", policy, err)
	}
	if allowed, err := repository.CacheAllowed(ctx, node, time.Minute); err != nil || !allowed {
		t.Fatalf("synced screen allowed = %v %v", allowed, err)
	}
	if _, err := repository.SyncCache(ctx, node, protocol.CacheReport{ClearedID: policy.ClearID}); err != nil {
		t.Fatal(err)
	}
	if got := call(http.MethodGet, path, "", 200); got.ClearPending || got.Report == nil || got.Policy.ClearID != "" {
		t.Fatalf("after acknowledgement = %+v", got)
	}
	call(http.MethodPost, "/nodes/00000000-0000-4000-8000-000000000079/cache/clear", "", 404)
}

type cacheTestAuth string

func (a cacheTestAuth) Authenticate(context.Context, string, ...string) (auth.Actor, error) {
	return auth.Actor{ID: string(a), Scopes: []string{operatorapi.ScopeNodeRead, operatorapi.ScopeNodeWrite}}, nil
}
func (cacheTestAuth) List(context.Context) ([]auth.TokenMetadata, error) { return nil, nil }
func (cacheTestAuth) Revoke(context.Context, string) (auth.TokenMetadata, error) {
	return auth.TokenMetadata{}, nil
}
