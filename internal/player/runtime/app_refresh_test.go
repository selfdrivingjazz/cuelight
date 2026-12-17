package runtime

import (
	"context"
	"net/url"
	"strconv"
	"testing"

	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// Observe what reaches the desktop window, after the normal reconciler and
// Chromium launch path. The signed web release does not change at upgrade.
type appWindow struct {
	mints    int
	launches []renderer.WebLaunch
}

func (w *appWindow) CreateAppToken(_ context.Context, mediaID string) (playerclient.AppToken, error) {
	w.mints++
	return playerclient.AppToken{Token: mediaID + strconv.Itoa(w.mints), APIURL: "https://control.example/api/v1"}, nil
}
func (w *appWindow) Launch(context.Context, string, string) (renderer.BrowserSession, error) {
	panic("expected a web launch")
}
func (w *appWindow) LaunchWeb(_ context.Context, l renderer.WebLaunch) (renderer.BrowserSession, error) {
	w.launches = append(w.launches, l)
	return w, nil
}
func (w *appWindow) Alive(context.Context) (bool, error) { return true, nil }
func (w *appWindow) Stop(context.Context) error          { return nil }

func TestAppRefreshRemintsOnSameRelease(t *testing.T) {
	h := newHarness(t, []byte("bootstrap"), DeliveryStream)
	h.runtime.config.Features = append(h.runtime.config.Features, "chromium")
	window := &appWindow{}
	browser, err := renderer.NewChromium(renderer.ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: window, AppTokens: window})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Stop(context.Background())
	h.runtime.deps.Renderer = browser
	h.controller.envelope, err = release.Sign("web-release", "publisher-1", release.PayloadV1{SchemaVersion: release.SchemaVersion, MinimumProtocolVersion: release.ProtocolV1,
		Presentation: release.Presentation{Kind: release.PresentationWeb, Web: &release.WebPresentation{URL: "https://example.com/guide", AppAccess: true, MediaID: "guide"}}, RequiredFeatures: []string{"chromium"}}, h.private)
	if err != nil {
		t.Fatal(err)
	}
	for _, generation := range []int64{1, 2, 2} {
		a := h.assignment(generation, DeliveryStream)
		a.ID = strconv.FormatInt(generation, 10)
		a.PresentationKind = release.PresentationWeb
		a.RemoteInput = true
		a.ShowQR = true
		if err := h.runtime.Reconcile(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	if len(window.launches) != 2 {
		t.Fatalf("launches=%d", len(window.launches))
	}
	for i, l := range window.launches {
		u, err := url.Parse(l.URL)
		if err != nil {
			t.Fatal(err)
		}
		params, err := url.ParseQuery(u.EscapedFragment())
		if err != nil || params.Get("cuelight-token") != "guide"+strconv.Itoa(i+1) || l.Remote == nil || !l.Remote.ShowQR {
			t.Fatalf("bad launch %d: %#v", i, l)
		}
	}
}
