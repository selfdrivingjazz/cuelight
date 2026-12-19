package importer

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"
)

// Exercise the production TLS transport, redirect checks and address pinning;
// only the validated numeric dial is routed to the local server.
func testPages(t *testing.T, handler http.Handler) Service {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	g := gateway{
		dns: func(_ context.Context, _, host string) ([]netip.Addr, error) {
			if host != "private.example.org." {
				t.Errorf("unexpected hostname %q", host)
			}
			return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("10.0.0.2")}, nil
		},
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "1.1.1.1:443" {
				t.Errorf("unexpected dial %q", addr)
				return nil, errPublic
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	client := g.pageClient()
	config := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	config.ServerName = "example.com"
	client.Transport.(*http.Transport).TLSClientConfig = config
	return Service{pages: client}
}

func TestPageRedirects(t *testing.T) {
	service := testPages(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Referer() != "" {
			t.Error("page probe used the wrong method or exposed the source URL")
		}
		switch r.URL.Path {
		case "/private":
			http.Redirect(w, r, "https://127.0.0.1/blocked", 302)
		case "/mixed":
			http.Redirect(w, r, "https://private.example.org/blocked", 307)
		case "/credentials":
			http.Redirect(w, r, "https://user@1.1.1.1/blocked", 301)
		case "/http":
			http.Redirect(w, r, "http://1.1.1.1/blocked", 308)
		case "/public":
			http.Redirect(w, r, "/blocked", 302)
		case "/loop":
			http.Redirect(w, r, "/loop", 302)
		case "/blocked", "/movie.mp4":
			w.WriteHeader(403)
		case "/missing":
			w.WriteHeader(404)
		case "/content":
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(401)
		case "/failed-video":
			w.WriteHeader(200)
		case "/framed":
			w.Header().Set("Content-Security-Policy", "frame-ancestors https://private.example.org")
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	for path, want := range map[string]error{
		"private": errPublic, "mixed": errPublic, "credentials": errPublic, "http": errHTTPS, "public": nil,
		"loop": publicError("The site redirected too many times."), "movie.mp4": errExtract, "content": errExtract,
		"missing": publicError("The site returned HTTP 404 during the import check."), "failed-video": errExtract,
		"framed": publicError("Site refused embedding (CSP frame-ancestors). Use the site's embed URL."),
	} {
		u, _ := url.Parse("https://1.1.1.1/" + path + "?signed=private")
		warning, err := service.checkPage(t.Context(), u, &url.URL{}, false)
		if !errors.Is(err, want) || (want == nil) != (warning == "Site blocked the import check (HTTP 403). Added as a web page.") {
			t.Errorf("%s: warning=%q err=%v, want %v", path, warning, err, want)
		}
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	u, _ := url.Parse("https://1.1.1.1/public?signed=private")
	if _, err := service.checkPage(ctx, u, &url.URL{}, true); Message(err) != "The site timed out during the import check." {
		t.Fatalf("timeout: %v", err)
	}
}

func TestPageFraming(t *testing.T) {
	page, _ := url.Parse("https://site.example.org/page")
	parent, _ := url.Parse("https://guide.example.org:8471")
	for _, tc := range []struct {
		xfo, csp, want string
	}{
		{"deny", "", "X-Frame-Options: DENY"},
		{"sameorigin", "frame-src *", "X-Frame-Options: SAMEORIGIN"},
		{"SAMEORIGIN", "frame-ancestors https://guide.example.org:8471", ""},
		{"DENY", "frame-ancestors *", ""},
		{"", "default-src 'none'; frame-src 'self'", ""},
		{"", "frame-ancestors 'none'", "CSP frame-ancestors"},
		{"", "FRAME-ANCESTORS 'self'", "CSP frame-ancestors"},
		{"", "frame-ancestors https://guide.example.org", "CSP frame-ancestors"},
		{"", "frame-ancestors 'self' https://*.example.org:*", ""},
		{"", "frame-ancestors https:, frame-ancestors 'self'", "CSP frame-ancestors"},
	} {
		headers := http.Header{}
		headers.Set("X-Frame-Options", tc.xfo)
		headers.Set("Content-Security-Policy", tc.csp)
		headers.Set("Content-Security-Policy-Report-Only", "frame-ancestors 'none'")
		if got := framingRefusal(headers, page, parent); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}
