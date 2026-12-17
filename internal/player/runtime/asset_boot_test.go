package runtime

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type bootController struct {
	*assetController
	control *client.Client
}

func (c bootController) GetAssignment(ctx context.Context, etag string, wait time.Duration) (client.AssignmentResult, error) {
	return c.control.GetAssignment(ctx, etag, wait)
}
func (c bootController) GetAppAssets(ctx context.Context) (*appassets.Envelope, time.Time, error) {
	return c.control.GetAppAssets(ctx)
}

type bootWindow struct {
	appWindow
	failedURL string
}

func (w *bootWindow) LaunchWeb(ctx context.Context, launch renderer.WebLaunch) (renderer.BrowserSession, error) {
	if w.failedURL == "" {
		w.failedURL = launch.URL
		return nil, errors.New("guide unavailable")
	}
	return w.appWindow.LaunchWeb(ctx, launch)
}

// Use the real mTLS assignment, token and empty-manifest clients. A Pi two
// minutes behind control must not even attempt navigation. Once synchronized,
// an unavailable guide still needs a fresh launch on the same assignment.
func TestAppAssetBootWaitsForTrustedClock(t *testing.T) {
	h, c, _, _ := assetHarness(t, 64)
	a := h.assignment(1, DeliveryStream)
	a.NodeID, a.PresentationKind = assetNode, release.PresentationWeb
	var polls, mints atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) == 0 {
			t.Error("missing player certificate")
		}
		switch r.URL.Path {
		case "/player/assignment":
			w.Header().Set("ETag", `"same"`)
			if polls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(a)
				return
			}
			if r.Header.Get("If-None-Match") != `"same"` || r.URL.Query().Get("waitSeconds") != "0" {
				t.Error("retry did not check current assignment immediately")
			}
			w.WriteHeader(http.StatusNotModified)
		case "/player/app-tokens":
			n := mints.Add(1)
			if n == 1 {
				w.Header().Set("Date", time.Now().UTC().Add(2*time.Minute).Format(http.TimeFormat))
			}
			if n == 2 {
				w.Header()["Date"] = nil
			}
			_ = json.NewEncoder(w).Encode(client.AppToken{Token: fmt.Sprintf("mint-%d", n), APIURL: "https://control.example/api/v1", AppAssets: true})
		case "/player/app-assets":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	server.StartTLS()
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	control, err := client.New(client.Config{BaseURL: server.URL, ServerCAPEM: ca, NodeCertificate: &server.TLS.Certificates[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer control.CloseIdleConnections()
	if e, _, err := control.GetAppAssets(t.Context()); err != nil || e != nil {
		t.Fatalf("expected empty manifest: %v %v", e, err)
	}
	window := &bootWindow{}
	browser, err := renderer.NewChromium(renderer.ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: window, AppTokens: control})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Stop(context.Background())
	r := h.runtime
	h.clock.now = time.Now()
	r.config.ReconnectMaximum = 2 * time.Second
	r.deps.Controller, r.deps.Renderer = bootController{c, control}, browser
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.afterReport = func() {
		n := len(c.reports)
		if n <= 2 && (window.failedURL != "" || len(window.launches) != 0 || r.assets.live.Load() != nil) {
			t.Fatal("untrusted clock reached the guide")
		}
		if n >= 4 {
			cancel()
		}
	}
	if err := r.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if polls.Load() != 4 || mints.Load() != 4 || len(window.launches) != 1 || r.Snapshot().ObservedGeneration != 1 {
		t.Fatalf("polls=%d mints=%d launches=%d snapshot=%+v", polls.Load(), mints.Load(), len(window.launches), r.Snapshot())
	}
	if !strings.Contains(window.failedURL, "mint-3") || !strings.Contains(window.launches[0].URL, "mint-4") || window.launches[0].AppAssets == nil {
		t.Fatal("retry did not mint fresh launch credentials")
	}
	if !slices.Equal(h.clock.sleeps, []time.Duration{time.Second, 2 * time.Second, 2 * time.Second, r.config.Probation}) {
		t.Fatalf("unbounded or missing retry delay: %v", h.clock.sleeps)
	}
}
