package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestSPAServesFilesAndFallsBackToIndex(t *testing.T) {
	handler := spaHandler(ControllerWeb, fstest.MapFS{
		"index.html":         {Data: []byte("<html>app</html>")},
		"assets/app-1a2b.js": {Data: []byte("console.log(1)")},
	})
	tests := []struct{ path, body, cache string }{
		{"/assets/app-1a2b.js", "console.log(1)", "public, max-age=31536000, immutable"},
		{"/screens/abc", "<html>app</html>", "no-cache"},
		{"/assets/missing.js", "<html>app</html>", "no-cache"},
		{"/../../etc/passwd", "<html>app</html>", "no-cache"},
	}
	for _, test := range tests {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != http.StatusOK || response.Body.String() != test.body || response.Header().Get("Cache-Control") != test.cache {
			t.Errorf("%s: %d %q cache %q", test.path, response.Code, response.Body.String(), response.Header().Get("Cache-Control"))
		}
	}
}

func TestRemoteDoesNotServeDashboard(t *testing.T) {
	handler := spaHandler(ControllerWeb, fstest.MapFS{
		"index.html":           {Data: []byte("dashboard")},
		"remote/remote.html":   {Data: []byte("phone")},
		"remote/assets/app.js": {Data: []byte("phone script")},
	})
	for path, want := range map[string]string{
		"/remote/session":         "phone",
		"/remote/assets/app.js":   "phone script",
		"/remote/assets/stale.js": "",
		"/remote/session/other":   "",
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if want == "" {
			if w.Code != 404 {
				t.Errorf("%s: expected 404, got %d", path, w.Code)
			}
		} else if w.Code != 200 || w.Body.String() != want || w.Header().Get("X-Cuelight-Phone") != "1" || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: %d %q %v", path, w.Code, w.Body.String(), w.Header())
		}
	}
}

func TestWebsiteNodeSuppressesReferrers(t *testing.T) {
	handler := spaHandler(WebsiteNode, fstest.MapFS{"index.html": {Data: []byte("<html>player</html>")}})
	for _, path := range []string{"/", "/index.html", "/screen"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != 200 || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("player page %s: %d %v", path, w.Code, w.Header())
		}
	}
}

func TestSPAWithoutBuiltAssetsExplainsHowToBuild(t *testing.T) {
	handler := spaHandler(WebsiteNode, fstest.MapFS{})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "pnpm build:web") {
		t.Fatalf("%d %q", response.Code, response.Body.String())
	}
}
