package mcpapi

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
	"github.com/selfdrivingjazz/cuelight/internal/control/testdb"
)

type bearerTransport string

func (token bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	request := r.Clone(r.Context())
	request.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(request)
}

func TestStreamableSDKScopes(t *testing.T) {
	st, _ := testdb.New(t)
	ctx := t.Context()
	actor := randomID()
	if err := st.EnsureActor(ctx, actor, "SDK operator"); err != nil {
		t.Fatal(err)
	}
	service := auth.NewService(st, pki.SystemClock(), rand.Reader)
	h, err := New("test", "", st, service, Services{Operator: operatorapi.Dependencies{Assets: st}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	for _, scopes := range [][]string{{"node_read", "node_write", "media_read", "media_write", "release_read", "assignment_read", "assignment_write", "security_admin"}, {"media_read"}, {"release_read"}} {
		t.Run(strings.Join(scopes, "-"), func(t *testing.T) {
			token, err := service.Create(ctx, actor, scopes)
			if err != nil {
				t.Fatal(err)
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "integration", Version: "1"}, nil)
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport(token.Secret)}, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			seen := map[string]bool{}
			for tool, err := range session.Tools(ctx, nil) {
				if err != nil {
					t.Fatal(err)
				}
				if seen[tool.Name] || tool.Annotations == nil || tool.Meta["mcp/role"] == nil {
					t.Fatalf("invalid tool %s", tool.Name)
				}
				seen[tool.Name] = true
			}
			if seen["list_assets"] != (scopes[0] != "release_read") || seen["list_releases"] != (scopes[0] != "media_read") || seen["get_screenshot"] != (len(scopes) > 1) {
				t.Fatal("wrong catalog for scope", scopes)
			}
			for _, name := range []string{"get_screenshot_content", "issue_admin_token", "activate_profile", "set_node_software_target", "rollout_software", "get_player_release", "create_enrollment_token", "get_app_context", "claim_browser_node", "create_node_remote_link", "revoke_browser_node", "list_admin_tokens"} {
				if seen[name] {
					t.Fatalf("unexpected credential surface %s", name)
				}
			}
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_assets", Arguments: args{"limit": 1}})
			if !seen["list_assets"] {
				if err == nil && !res.IsError {
					t.Fatal("unscoped call succeeded")
				}
				return
			}
			if err != nil || res.IsError || len(res.Content) != 1 {
				t.Fatalf("SDK list_assets: %v", err)
			}
			var out args
			if json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out) != nil || out["page"] == nil {
				t.Fatal("missing page")
			}
		})
	}
	placementToken, err := service.Create(ctx, actor, []string{placement.Scope})
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{placementToken.Secret, "cm1." + randomID(), "app-" + randomID()} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("protocol credential admitted: %d", w.Code)
		}
	}
}
