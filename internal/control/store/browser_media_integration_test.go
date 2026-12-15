package store

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/playerapi"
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
	handler := webnode.NewBrowserHandler(s, playerapi.NewHandler(player))
	request := func(method, path, bearer, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if method == "GET" {
			r.Header.Set("Range", "bytes=-2")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s = %d, want %d", method, r.URL.Path, w.Code, want)
		}
		return w
	}
	lease := func(previous string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"token": previous})
		w := request("POST", "/media-tokens", parent, string(body), 200)
		var media struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &media); err != nil || len(media.Token) < 43 || media.Token == parent || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("invalid media lease response")
		}
		return media.Token
	}
	token := lease("")
	path := "/player/artifacts/" + obj.Digest + "/content?access_token=" + token
	request("HEAD", path, "", "", 200)
	request("GET", strings.Replace(path, obj.Digest, strings.Repeat("0", 64), 1), "", "", 403)
	request("GET", "/player/assignment?access_token="+token, "", "", 401)
	request("POST", "/player/reports", token, "{}", 401)
	request("POST", "/media-tokens", token, "{}", 401)
	request("POST", "/credentials:renew", token, "", 401)
	now = now.Add(time.Hour)
	renewed, err := s.Renew(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	parent = renewed.Token
	if w := request("GET", path, "", "", 206); w.Body.String() != "ie" {
		t.Fatal("seek failed after rotation")
	}
	if lease(token) != token {
		t.Fatal("live URL token changed on renewal")
	}
	now = now.Add(time.Hour)
	request("HEAD", path, "", "", 200)
	now = now.Add(time.Hour)
	request("HEAD", path, "", "", 401)
	fresh := lease(token)
	if fresh == token {
		t.Fatal("resurrected expired token")
	}
	path = strings.Replace(path, token, fresh, 1)
	request("GET", path, "", "", 206)
	exec(`UPDATE node_release_authorizations SET role = 'lkg' WHERE node_id = $1 AND role = 'desired'`, node.ID)
	request("GET", path, "", "", 403)
	exec(`UPDATE node_release_authorizations SET role = 'desired' WHERE node_id = $1 AND role = 'lkg'`, node.ID)
	now = now.Add(90 * time.Minute)
	if lease(fresh) != fresh {
		t.Fatal("early lease expiry")
	}
	// The media deadline is now later than its parent. Neither parent expiry
	// nor explicit revocation may leave a usable media URL.
	now = now.Add(30 * time.Minute)
	request("GET", path, "", "", 401)
	now = now.Add(-time.Minute)
	request("GET", path, "", "", 206)
	if err := s.RevokeNode(ctx, node.ID); err != nil {
		t.Fatal(err)
	}
	request("GET", path, "", "", 401)
}
