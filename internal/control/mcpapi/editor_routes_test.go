package mcpapi

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/app"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/mcpapi/internal/inventory"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/testdb"
)

// The generator's TestRouteInventory checks the union of these catalogs against
// production registrations. No native route, including a public probe, may use
// the editor bearer. Library operations are only available on their separate mount.
func TestEditorEveryRouteAndTool(t *testing.T) {
	ctx := t.Context()
	repo, _ := testdb.New(t)
	actor := randomID()
	if err := repo.EnsureActor(ctx, actor, "Editor"); err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewService(repo, pki.SystemClock(), rand.Reader)
	link, err := tokens.CreateEditor(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	deps := Services{EditorOrigin: "https://editor.example", EditorIngress: rand.Text() + rand.Text(), Operator: operatorapi.Dependencies{Auth: tokens, Playlists: repo, Assets: repo}}
	server, err := New("test", "", repo, tokens, deps)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/control/", server.Editor)
	mux.Handle("/mcp", server)
	mux.Handle("/api/v1/", http.StripPrefix("/api/v1", operatorapi.NewHandler(deps.Operator)))
	handler := app.NewHandler("test", nil, mux)
	param := regexp.MustCompile(`\{[^}]+\}`)
	call := func(method, path string, body []byte, ingress bool) int {
		r := httptest.NewRequest(method, param.ReplaceAllString(path, actor), bytes.NewReader(body))
		r.RemoteAddr = "127.0.0.1:3333"
		if ingress {
			r.Header.Set("X-Cuelight-Editor-Ingress", deps.EditorIngress)
		}
		r.Header.Set("Authorization", "Bearer "+link.Secret)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	if got := call("GET", editorAPI+"/session", nil, true); got != 200 {
		t.Fatalf("valid editor token: %d", got)
	}
	if got := call("GET", editorAPI+"/session", nil, false); got != 403 {
		t.Fatalf("missing ingress credential: %d", got)
	}
	count := 0
	deny := func(method, path, tool string, body []byte) {
		count++
		got := call(method, path, body, true)
		if got != 401 && got != 403 {
			t.Errorf("%s %s %s: got %d", method, path, tool, got)
		}
	}
	routes := map[string]bool{}
	var all map[string]operation
	if err := json.Unmarshal(manifest, &all); err != nil {
		t.Fatal(err)
	}
	for _, op := range all {
		if op.Role == "" {
			t.Fatalf("unclassified route: %s", op.Path)
		}
		path := op.Path
		if path != "/health" && !strings.HasPrefix(path, "/updates/") {
			path = "/api/v1" + path
		}
		routes[op.Method+" "+path] = true
	}
	for route := range inventory.ProtocolRoutes {
		if route != "GET "+editorAPI+"/session" {
			routes[route] = true
		}
	}
	for route := range routes {
		method, path, _ := strings.Cut(route, " ")
		if method == "*" {
			for _, m := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
				deny(m, path, "", nil)
			}
			continue
		}
		deny(method, path, "", nil)
		if method == "GET" && !routes["HEAD "+path] {
			deny("HEAD", path, "", nil)
		}
	}
	ops, err := operations(deps)
	if err != nil {
		t.Fatal(err)
	}
	for id, op := range ops {
		if _, classified := all[id]; !classified {
			switch id {
			case "createEditorLink", "play", "clearOverride", "nowPlaying", "importMedia", "nodeSignal", "getProgramState", "auditEvents":
			default:
				t.Errorf("unclassified tool %s", op.Name)
			}
		}
		deny("POST", "/mcp", op.Name, enc(fields{"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": fields{"name": op.Name, "arguments": fields{}}}))
	}
	t.Logf("%d native REST, %d additional protocol and UI registrations, %d MCP tools; %d denials including implicit methods; editor session 200 with ingress, 403 without", len(all), len(inventory.ProtocolRoutes), len(ops), count)
}
