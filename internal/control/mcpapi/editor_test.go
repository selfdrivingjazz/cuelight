package mcpapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/playlist"
	"github.com/selfdrivingjazz/cuelight/internal/control/testdb"
)

func TestEditorRouteInventory(t *testing.T) {
	ops, err := operations(Services{})
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{}
	for _, route := range []string{
		"GET /media", "GET /media/{mediaId}", "GET /media/{mediaId}/content", "HEAD /media/{mediaId}/content", "GET /media/{mediaId}/thumbnail",
		"POST /media", "PATCH /media/{mediaId}", "DELETE /media/{mediaId}", "GET /playlists", "GET /playlists/{playlistId}", "POST /playlists", "PATCH /playlists/{playlistId}",
		"GET /assets", "GET /assets/{assetId}", "POST /uploads", "HEAD /uploads/{uploadId}", "PATCH /uploads/{uploadId}", "POST /uploads/{uploadId}/complete",
	} {
		allowed[route] = true
	}
	for _, id := range editorOperations {
		op := ops[id]
		route := op.Method + " " + op.Path
		if !allowed[route] || op.Role != "member" || len(op.Scopes) != 1 || op.Scopes[0] != "media_read" && op.Scopes[0] != "media_write" {
			t.Errorf("unexpected editor operation %s: %s", id, route)
		}
		delete(allowed, route)
	}
	if len(allowed) > 0 {
		t.Fatalf("missing editor routes: %v", allowed)
	}
}

type editorClock struct{ now time.Time }

func (c *editorClock) Now() time.Time { return c.now }

func TestEditorDelegationAndExpiry(t *testing.T) {
	ctx := t.Context()
	st, db := testdb.New(t)
	clock := &editorClock{time.Now().UTC().Truncate(time.Microsecond)}
	tokens := auth.NewService(st, clock, rand.Reader)
	owner := randomID()
	if err := st.EnsureActor(ctx, owner, "Library"); err != nil {
		t.Fatal(err)
	}
	item, _, err := st.CreateWebMedia(ctx, media.Mutation{ActorID: owner}, media.Media{ID: randomID(), URL: "https://example.com/film", Title: "Film"})
	if err != nil {
		t.Fatal(err)
	}
	creation := playlist.Mutation{ActorID: owner, IdempotencyKey: randomID()}
	input := playlist.Input{Name: "Film night", Items: []playlist.ItemInput{{MediaID: item.ID, Position: 1, DurationSeconds: 30}}}
	list, err := st.CreatePlaylist(ctx, creation, input)
	if err != nil {
		t.Fatal(err)
	}
	pub, key, _ := ed25519.GenerateKey(nil)
	g := &grant{Issuer: "https://mount.example", Audience: "https://control.example/mcp", Role: "member", Scopes: []string{"editor_mint"}, EditorService: "service:chiba", key: pub}
	const origin = "http://editor.example:8443"
	ops, err := operations(Services{EditorOrigin: origin, Operator: operatorapi.Dependencies{Playlists: st, Assets: st}})
	if err != nil {
		t.Fatal(err)
	}
	s := service{auth: tokens, ops: ops, store: st, editorOrigin: origin}
	op := ops["createEditorLink"]
	if op.allowed(principal{role: "organizer", actor: auth.Actor{Scopes: g.Scopes}}) {
		t.Fatal("direct operator got mint")
	}
	if _, err = tokens.Create(ctx, owner, []string{"library_edit"}); !errors.Is(err, auth.ErrInvalidArgument) {
		t.Fatal("unlimited editor accepted")
	}
	type link struct {
		URL, TokenID string
		ExpiresAt    time.Time
	}
	signed := func(subject, via, role string, a fields) (principal, []byte) {
		raw, _ := json.Marshal(a)
		now := time.Now().Unix()
		msg, _ := json.Marshal(claims{Type: "mcp-delegation-v1", Iss: g.Issuer, Aud: g.Audience, Sub: subject, Name: "Test Member", Via: via, Role: role, JTI: randomID(), Op: op.Name, Hash: fmt.Sprintf("%x", sha256.Sum256(raw)), Iat: now, Exp: now + 45})
		encode := base64.RawURLEncoding.EncodeToString
		payload := encode(msg)
		p := principal{grant: g, role: "member", actor: auth.Actor{Scopes: g.Scopes}, signature: payload + "." + encode(ed25519.Sign(key, []byte(payload)))}
		return p, raw
	}
	issue := func(subject, via, role string) (link, error) {
		p, raw := signed(subject, via, role, fields{"playlistId": list.ID})
		result, err := s.invoke(ctx, p, "createEditorLink", op, raw)
		var l link
		if err == nil {
			err = json.Unmarshal(result, &l)
		}
		return l, err
	}
	const sub = "123456789012345678"
	for name, bad := range map[string][3]string{
		"OAuth": {sub, "oauth", "member"}, "remote voice": {sub, "service:voice", "member"},
		"character": {sub, "service:character", "member"}, "kiosk": {"kiosk:lobby", g.EditorService, "kiosk"},
		"non-member": {sub, g.EditorService, "guest"}, "synthetic": {"eval:someone", g.EditorService, "member"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := issue(bad[0], bad[1], bad[2]); !errors.Is(err, denied) {
				t.Fatalf("mint: %v", err)
			}
		})
	}
	t.Run("operator token", func(t *testing.T) {
		admin, err := tokens.Create(ctx, owner, []string{auth.ScopeSecurityAdmin})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+admin.Secret)
		p, err := s.authenticate(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.invoke(ctx, p, "createEditorLink", op, enc(fields{"playlistId": list.ID})); !errors.Is(err, denied) {
			t.Fatalf("mint: %v", err)
		}
	})
	l, err := issue(sub, g.EditorService, "member")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(l.URL)
	if err != nil || u.RawQuery != "" || u.Path != "/control/library/playlists/"+list.ID || !strings.HasPrefix(u.Fragment, "token="+auth.EditorPrefix) || !l.ExpiresAt.Equal(clock.now.Add(12*time.Hour)) {
		t.Fatal("wrong editor link")
	}
	secret := strings.TrimPrefix(u.Fragment, "token=")
	t.Log("Chiba + member: issued a 12-hour link")
	for name, extra := range map[string]any{"scopes": []string{"security_admin"}, "ttlSeconds": 43201, "expiresAt": l.ExpiresAt.Add(time.Hour), "tokenId": l.TokenID} {
		t.Run("reject_"+name, func(t *testing.T) {
			p, raw := signed(sub, g.EditorService, "member", fields{"playlistId": list.ID, name: extra})
			if _, err := s.invoke(ctx, p, "createEditorLink", op, raw); !errors.Is(err, invalid) {
				t.Fatalf("mint: %v", err)
			}
		})
	}
	t.Run("mismatched playlist", func(t *testing.T) {
		p, _ := signed(sub, g.EditorService, "member", fields{"playlistId": randomID()})
		if _, err := s.invoke(ctx, p, "createEditorLink", op, enc(fields{"playlistId": list.ID})); !errors.Is(err, denied) {
			t.Fatalf("mint: %v", err)
		}
	})
	if _, err = tokens.Authenticate(ctx, secret); !errors.Is(err, auth.ErrInvalidCredential) {
		t.Fatal("editor accepted as operator")
	}
	ingress := rand.Text() + rand.Text()
	handler := s.editorHandler(ingress)
	call := func(method, path, peer, proxy string, body []byte) int {
		r := httptest.NewRequest(method, editorAPI+path, bytes.NewReader(body))
		r.RemoteAddr = peer + ":9000"
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}))
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("X-Cuelight-Editor-Ingress", proxy)
		r.Header.Set("If-Match", `"v1"`)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	for _, test := range []struct {
		peer, key string
		status    int
	}{{"127.0.0.1", ingress, 200}, {"192.0.2.1", ingress, 200}, {"127.0.0.1", "", 403}, {"192.0.2.2", ingress, 403}} {
		if got := call("GET", "/session", test.peer, test.key, nil); got != test.status {
			t.Errorf("ingress %s got %d", test.peer, got)
		}
	}
	const host = "127.0.0.1"
	var all map[string]operation
	if err = json.Unmarshal(manifest, &all); err != nil {
		t.Fatal(err)
	}
	placeholders := regexp.MustCompile(`\{[^}]+\}`)
	for id, route := range all {
		if slices.Contains(editorOperations, id) {
			continue
		}
		path := placeholders.ReplaceAllString(route.Path, randomID())
		if got := call(route.Method, path, host, ingress, nil); got != 404 && got != 405 {
			t.Errorf("%s %s not excluded: %d", route.Method, path, got)
		}
	}
	patch, _ := json.Marshal(fields{"name": "Updated", "items": []fields{{"mediaId": item.ID, "position": 1, "durationSeconds": 45}}})
	if got := call("PATCH", "/playlists/"+list.ID, host, ingress, patch); got != 200 {
		t.Fatalf("playlist patch returned %d", got)
	}
	replay, err := st.CreatePlaylist(ctx, creation, input)
	if err != nil || replay.ID != list.ID || replay.Version != 1 || replay.Name != input.Name {
		t.Fatalf("lost create replay: %v", err)
	}
	input.Name = "Different"
	if _, err = st.CreatePlaylist(ctx, creation, input); !errors.Is(err, auth.ErrIdempotencyConflict) {
		t.Fatalf("reused create key: %v", err)
	}
	var count int
	if err = db.QueryRow(`SELECT count(*) FROM audit_events a JOIN actors m ON m.id=a.actor_id WHERE m.mcp_subject=$1 AND a.action IN ('mcp.create_editor_link','mcp.update_playlist') AND result->>'outcome'='ok' AND result->>'resource'=$2 AND NOT result::text LIKE '%cuelight_editor_%'`, sub, list.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("missing attributed audit: %d %v", count, err)
	}
	t.Run("replayed proof", func(t *testing.T) {
		p, raw := signed(sub, g.EditorService, "member", fields{"playlistId": list.ID})
		if _, err := s.invoke(ctx, p, "createEditorLink", op, raw); err != nil {
			t.Fatal(err)
		}
		if _, err := s.invoke(ctx, p, "createEditorLink", op, raw); !errors.Is(err, denied) {
			t.Fatalf("replay: %v", err)
		}
	})
	for range 3 {
		if _, err = issue(sub, g.EditorService, "member"); err != nil {
			t.Fatal(err)
		}
	}
	// A new service instance against the same database must retain the quota.
	s = service{auth: auth.NewService(st, clock, rand.Reader), ops: ops, store: st, editorOrigin: origin}
	if _, err = issue(sub, g.EditorService, "member"); !errors.Is(err, denied) {
		t.Fatalf("sixth mint: %v", err)
	}
	t.Log("5/h enforced after rebuilding the service")
	if _, err = issue("123456789012345679", g.EditorService, "member"); err != nil {
		t.Fatal(err)
	}
	clock.now = l.ExpiresAt
	for _, id := range editorOperations {
		route := ops[id]
		if got := call(route.Method, placeholders.ReplaceAllString(route.Path, item.ID), host, ingress, nil); got != 401 {
			t.Errorf("expired %s got %d", id, got)
		}
	}
	clock.now = l.ExpiresAt.Add(-time.Second)
	if _, err = tokens.Revoke(auth.WithActor(ctx, auth.Actor{ID: owner, Scopes: []string{auth.ScopeSecurityAdmin}}), l.TokenID); err != nil {
		t.Fatal(err)
	}
	if got := call("GET", "/playlists/"+list.ID, host, ingress, nil); got != 401 {
		t.Fatalf("revoked got %d", got)
	}
}
