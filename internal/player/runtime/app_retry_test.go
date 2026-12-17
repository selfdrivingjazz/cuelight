package runtime

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type retryController struct {
	*assetController
	assignment client.Assignment
}

func (c retryController) GetAssignment(_ context.Context, etag string, _ time.Duration) (client.AssignmentResult, error) {
	return client.AssignmentResult{Assignment: c.assignment, ETag: "app", NotModified: etag == "app", ServerTime: time.Now()}, nil
}

type retrySession struct {
	dieDuringProbation bool
	checked, stopped   bool
}

func (s *retrySession) Alive(context.Context) (bool, error) {
	alive := !s.stopped && !(s.dieDuringProbation && s.checked)
	s.checked = true
	return alive, nil
}
func (s *retrySession) Stop(context.Context) error { s.stopped = true; return nil }

type retryWindows struct {
	assetWindow
	t           *testing.T
	videoDigest string
	mediaURL    string
	media       []*retrySession
	attempts    []renderer.WebLaunch
}

func (w *retryWindows) Launch(_ context.Context, target, _ string) (renderer.BrowserSession, error) {
	base := strings.TrimSuffix(target, "/")
	response, err := http.Post(base+"/bridge/v1/ready", "application/json", nil)
	if err != nil {
		return nil, err
	}
	response.Body.Close()
	if response.StatusCode != 204 {
		w.t.Fatalf("media not ready: %d", response.StatusCode)
	}
	w.mediaURL = base + "/bridge/v1/media/" + w.videoDigest
	session := &retrySession{}
	w.media = append(w.media, session)
	return session, nil
}

func (w *retryWindows) checkPlayback() {
	w.t.Helper()
	if w.media[len(w.media)-1].stopped {
		w.t.Fatal("stopped fallback before app was ready")
	}
	r, err := http.NewRequest(http.MethodGet, w.mediaURL, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	r.Header.Set("Range", "bytes=2-4")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 206 || string(data) != "deo" {
		w.t.Fatalf("fallback seek failed: %d %q %v", resp.StatusCode, data, err)
	}
}

func (w *retryWindows) LaunchWeb(_ context.Context, launch renderer.WebLaunch) (renderer.BrowserSession, error) {
	w.checkPlayback()
	w.attempts = append(w.attempts, launch)
	switch len(w.attempts) {
	case 1:
		return &retrySession{dieDuringProbation: true}, nil
	case 2, 3:
		return nil, errors.New("guide unavailable")
	default:
		return &retrySession{}, nil
	}
}

// A document may pass the initial liveness check and die before probation
// ends. Restore the last video once, then keep that same session and range
// server through failed retries. Only a live replacement may retire them.
func TestAppAssetProbationRetryPreservesRollbackPlayback(t *testing.T) {
	h, c, _, _ := assetHarness(t, 64)
	r := h.runtime
	h.clock.now = time.Now()
	app := h.controller.envelope
	video := []byte("video")
	h.installRelease(t, video, DeliveryCacheThenPlay)
	c.artifacts[h.artifactDigest] = video
	windows := &retryWindows{assetWindow: assetWindow{optIn: true}, t: t, videoDigest: h.artifactDigest}
	browser, err := renderer.NewChromium(renderer.ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: windows, AppTokens: windows})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Stop(context.Background())
	r.deps.Renderer = browser
	if err := r.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(t.Context(), h.assignment(1, DeliveryCacheThenPlay)); err != nil {
		t.Fatal(err)
	}
	videoRelease := r.Snapshot().RenderingDigest
	h.controller.envelope = app
	a := h.assignment(2, DeliveryStream)
	a.NodeID, a.PresentationKind = assetNode, release.PresentationWeb
	r.deps.Controller = retryController{c, a}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.afterReport = func() {
		if len(c.reports) >= 4 {
			cancel()
			return
		}
		if r.Snapshot().RenderingDigest != videoRelease || len(windows.media) != 2 {
			t.Fatalf("fallback lost or restarted: %+v launches=%d", r.Snapshot(), len(windows.media))
		}
		windows.checkPlayback()
	}
	if err := r.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(windows.attempts) != 4 || r.Snapshot().ObservedGeneration != 2 || len(windows.media) != 2 || !windows.media[1].stopped {
		t.Fatalf("retry did not recover: %+v attempts=%d media launches=%d", r.Snapshot(), len(windows.attempts), len(windows.media))
	}
	seen := map[string]bool{}
	for _, attempt := range windows.attempts {
		if attempt.AppAssets == nil || seen[attempt.AppAssets.Token] {
			t.Fatal("missing or reused launch grant")
		}
		seen[attempt.AppAssets.Token] = true
	}
	if !slices.Equal(h.clock.sleeps, []time.Duration{r.config.Probation, r.config.Probation, time.Second, 2 * time.Second, 4 * time.Second, r.config.Probation}) {
		t.Fatalf("unexpected retry pacing: %v", h.clock.sleeps)
	}
}
