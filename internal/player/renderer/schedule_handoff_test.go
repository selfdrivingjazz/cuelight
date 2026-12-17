package renderer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// A slower document gets superseded by a new launch, but a playlist
// transition updates just the visible fallback while that document loads.
type slowAppDesktop struct {
	mu      sync.Mutex
	staging bool
	visible []string
}

func (d *slowAppDesktop) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/windows":
		defer r.Body.Close()
		var page struct {
			URL        string `json:"url"`
			Transition *bool  `json:"scheduleTransition"`
		}
		if err := json.NewDecoder(r.Body).Decode(&page); err != nil {
			return nil, err
		}
		u, err := url.Parse(page.URL)
		if err != nil {
			return nil, err
		}
		if page.Transition == nil || !*page.Transition {
			d.staging = false
		}
		if page.Transition == nil && u.Query().Has("cuelightScreenContext") {
			d.staging = true
			d.mu.Unlock()
			time.Sleep(3500 * time.Millisecond)
			d.mu.Lock()
			if !d.staging {
				w.WriteHeader(http.StatusConflict)
				break
			}
			d.staging = false
		}
		d.visible = append(d.visible, u.Path)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":"%d"}`, len(d.visible))
	case r.Method == http.MethodGet && r.URL.Path == fmt.Sprintf("/v1/windows/%d", len(d.visible)):
		fmt.Fprint(w, `{"alive":true}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return w.Result(), nil
}

func TestChromiumScheduleAdvancesWhileAppStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		desktop := &slowAppDesktop{}
		launcher, err := NewHTTPBrowserLauncher("http://127.0.0.1:1234", "desktop", &http.Client{Transport: desktop})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: launcher, AppTokens: &appTokens{}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Stop(t.Context())
		at := func(second int) time.Time { return time.Now().Add(time.Duration(second) * time.Second) }
		playlist := Candidate{Kind: release.PresentationMediaSchedule, ReleaseDigest: "playlist", WindowStart: at(-1), WindowEnd: at(6), Schedule: []ScheduleItem{
			{ID: "a", StartsAt: at(-1), EndsAt: at(1), WebURL: "https://example.com/a?cuelightScreenContext=site"},
			{ID: "b", StartsAt: at(1), EndsAt: at(2), Source: cachedMedia(t, "video").Path, MediaType: "video/mp4", Fit: "fit"},
			{ID: "c", StartsAt: at(3), EndsAt: at(4), WebURL: "https://example.com/c"},
			{ID: "late", StartsAt: at(4), EndsAt: at(6), WebURL: "https://example.com/late"},
		}}
		ctx := t.Context()
		if err := c.Prepare(ctx, playlist); err != nil {
			t.Fatal(err)
		}
		// No TCP listener in the virtual clock: run the real scheduler with
		// the same bridge base it would receive from Start.
		if err := c.startSchedule(ctx, c.pending, "http://127.0.0.1:9876"); err != nil {
			t.Fatal(err)
		}
		if err := c.Commit(ctx, playlist); err != nil {
			t.Fatal(err)
		}
		app := Candidate{Kind: release.PresentationWeb, ReleaseDigest: "guide", WebURL: "https://app.example/guide", AppAccess: true, MediaID: "guide"}
		if err := c.Prepare(ctx, app); err != nil {
			t.Fatal(err)
		}
		if err := c.Start(ctx, app); err != nil {
			t.Fatal(err)
		}
		if err := c.Commit(ctx, app); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		status, err := c.Current(ctx)
		if err != nil || !status.Healthy || status.ReleaseDigest != app.ReleaseDigest {
			t.Fatalf("current=%+v err=%v", status, err)
		}
		if !slices.Equal(desktop.visible, []string{"/a", "/items/b.html", "/blank.html", "/c", "/guide"}) {
			t.Fatalf("on screen: %v", desktop.visible)
		}
	})
}
