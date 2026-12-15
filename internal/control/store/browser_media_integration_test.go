package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/playerapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/transaction"
	"github.com/selfdrivingjazz/cuelight/internal/control/webnode"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

func TestPostgresBrowserMediaLease(t *testing.T) {
	repo, db := newPostgresTestStore(t)
	ctx := t.Context()
	const actor = "11111111-1111-4111-8111-111111111111"
	const assetID = "22222222-2222-4222-8222-222222222222"
	const mediaID = "33333333-3333-4333-8333-333333333333"
	if err := repo.EnsureActor(ctx, actor, "operator"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	s := &webnode.Service{Repository: repo, NewID: repo.newUUID, Now: func() time.Time { return now }, Config: webnode.Config{CredentialTTL: 4 * time.Hour}}
	claim, err := s.StartClaim(ctx, "TV")
	if err != nil {
		t.Fatal(err)
	}
	node, err := s.RedeemClaim(ctx, actor, claim.Code, "Test TV")
	if err != nil {
		t.Fatal(err)
	}
	status, err := s.PollClaim(ctx, claim.ClaimID, claim.PollToken)
	if err != nil {
		t.Fatal(err)
	}
	parent := status.Credential.Token
	cas, err := localcas.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cas.Put(strings.NewReader("movie"), "")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO artifacts (digest, size_bytes, media_type, state) VALUES ($1, 5, 'video/mp4', 'ready')`, obj.Digest)
	exec(`INSERT INTO assets (id, name) VALUES ($1, 'clip')`, assetID)
	exec(`INSERT INTO asset_artifacts (asset_id, artifact_digest, role) VALUES ($1, $2, 'original')`, assetID, obj.Digest)
	exec(`INSERT INTO media (id, asset_id, title, created_by, updated_by) VALUES ($1, $2, 'Clip', $3, $3)`, mediaID, assetID, actor)
	assigner := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
	zero := int64(0)
	if _, err := assigner.AssignTarget(ctx, assignment.Mutation{ActorID: actor, IdempotencyKey: "browser-media-assignment-1"}, node.ID, assignment.Target{MediaID: mediaID, DeliveryMode: assignment.DeliveryStream, ExpectedGeneration: &zero}); err != nil {
		t.Fatal(err)
	}
	player, err := playerapi.NewService(repo, repo, NewLocalCASReader(cas), playerapi.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	player.Identity = s.Identity
	player.BrowserArtifact = s.AdmitArtifact
	handler := webnode.NewBrowserHandler(s, playerapi.NewHandler(player))
	request := func(method, path, bearer, body string, want int, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if method == "GET" {
			r.Header.Set("Range", "bytes=-2")
		}
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s = %d, want %d", method, r.URL.Path, w.Code, want)
		}
		if strings.HasPrefix(r.URL.Path, "/player/artifacts/") {
			if w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("unsafe artifact caching/referrer policy on %d response", want)
			}
		}
		return w
	}
	lease := func(previous string, wantSeconds int) string {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"token": previous})
		w := request("POST", "/media-tokens", parent, string(body), 200)
		var media struct {
			Token            string `json:"token"`
			ExpiresInSeconds int    `json:"expiresInSeconds"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &media); err != nil || len(media.Token) < 43 || media.Token == parent || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("invalid media lease response")
		}
		if media.ExpiresInSeconds != wantSeconds {
			t.Fatalf("grant lifetime %d, want %d", media.ExpiresInSeconds, wantSeconds)
		}
		return media.Token
	}
	token := lease("", 7200)
	base := "/player/artifacts/" + obj.Digest + "/content"
	path := base + "?access_token=" + token
	request("HEAD", base, parent, "", 200)
	request("HEAD", base+"?access_token="+parent, "", "", 401)
	request("GET", base+"?access_token="+parent, "", "", 401)
	request("GET", path+"&access_token="+parent, "", "", 401)
	request("GET", path, parent, "", 401)
	request("GET", base, token, "", 401)
	tag := request("HEAD", path, "", "", 200).Header().Get("ETag")
	request("GET", path, "", "", 200, "Range", "")
	request("GET", path, "", "", 304, "If-None-Match", tag)
	request("GET", path, "", "", 416, "Range", "bytes=99-")
	if w := request("GET", path, "", "", 206); w.Body.String() != "ie" {
		t.Fatal("suffix range failed")
	}
	request("GET", strings.Replace(path, obj.Digest, strings.Repeat("0", 64), 1), "", "", 403)
	request("GET", "/player/assignment?access_token="+token, "", "", 401)
	request("POST", "/player/reports", token, "{}", 401)
	request("POST", "/media-tokens", token, "{}", 401)
	request("POST", "/credentials:renew", token, "", 401)
	now = now.Add(time.Hour)
	if lease(token, 3600) != token {
		t.Fatal("valid same-parent token replaced")
	}
	renewed, err := s.Renew(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	parent = renewed.Token
	request("GET", path, "", "", 401, "If-None-Match", tag)
	next := lease(token, 7200)
	if next == token {
		t.Fatal("rotated credential inherited its predecessor's grant")
	}
	path = base + "?access_token=" + next
	request("GET", path, "", "", 206)
	assign := func(generation int64, targetID, key string) {
		t.Helper()
		_, err := assigner.AssignTarget(ctx, assignment.Mutation{ActorID: actor, IdempotencyKey: key}, node.ID, assignment.Target{MediaID: targetID, DeliveryMode: assignment.DeliveryStream, ExpectedGeneration: &generation})
		if err != nil {
			t.Fatal(err)
		}
	}
	assign(1, insertFileMedia(t, db, actor), "browser-media-assignment-2")
	request("GET", path, "", "", 403, "If-None-Match", tag)
	assign(2, mediaID, "browser-media-assignment-3")
	request("GET", path, "", "", 206)

	now = now.Add(90 * time.Minute)
	if lease(next, 1800) != next {
		t.Fatal("grant changed before absolute expiry")
	}
	credential, err := s.Authenticate(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	// A grant expiring during lock contention must be replaced, not extended.
	testBlockedMediaLease(t, db, repo, credential, next, now, now.Add(30*time.Minute), false)
	now = now.Add(30 * time.Minute)
	request("GET", path, "", "", 401)
	now = now.Add(30 * time.Minute)
	fresh := lease(next, 5400)
	if fresh == next {
		t.Fatal("resurrected expired media grant")
	}
	path = base + "?access_token=" + fresh
	request("GET", path, "", "", 206)
	testBlockedMediaLease(t, db, repo, credential, fresh, now, credential.ExpiresAt, false)
	now = credential.ExpiresAt
	request("GET", path, "", "", 401)
	request("POST", "/media-tokens", parent, "{}", 401)
	now = now.Add(-time.Minute)
	request("GET", path, "", "", 206)
	testBlockedMediaLease(t, db, repo, credential, fresh, now, now, true)
	request("GET", path, "", "", 401)
}

// Wait until PostgreSQL observes the lock waiter before advancing the clock.
func testBlockedMediaLease(t *testing.T, db *sql.DB, repo *Store, parent webnode.Credential, grant string, before, after time.Time, revoke bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var blocker int
	if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM browser_node_credentials WHERE id = $1 FOR UPDATE`, parent.ID).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	advanced := make(chan struct{})
	clock := func() time.Time {
		select {
		case <-advanced:
			return after
		default:
			return before
		}
	}
	type result struct {
		reused  bool
		expires time.Time
		err     error
	}
	done := make(chan result, 1)
	go func() {
		reused, expires, err := repo.LeaseBrowserMedia(ctx, parent.ID, webnode.Hash(grant), webnode.Hash("new-page"), clock, 2*time.Hour)
		done <- result{reused, expires, err}
	}()
	for {
		var blocked bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, blocker).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-done:
			t.Fatal("grant creation bypassed parent lock")
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(advanced)
	if revoke {
		txCtx, _ := transaction.Bind(ctx, tx)
		if err := repo.RevokeBrowserNode(txCtx, parent.NodeID, after); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if revoke || !after.Before(parent.ExpiresAt) {
		if !errors.Is(got.err, webnode.ErrUnauthorized) {
			t.Fatalf("invalid parent accepted: %v", got.err)
		}
	} else if got.reused || got.err != nil || !got.expires.Equal(parent.ExpiresAt) {
		t.Fatalf("grant expiry across lock wait: %+v", got)
	}
}
