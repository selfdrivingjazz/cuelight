package renderer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type webLauncher struct {
	launches chan WebLaunch
	session  *inputSession
}

func (l *webLauncher) Launch(context.Context, string, string) (BrowserSession, error) {
	panic("web candidates must not use bridge launches")
}

func (l *webLauncher) LaunchWeb(_ context.Context, launch WebLaunch) (BrowserSession, error) {
	l.launches <- launch
	return l.session, nil
}

type inputSession struct {
	capturingBrowserSession
	batches chan []playerclient.RemoteEvent
}

func (s *inputSession) SendInput(_ context.Context, events []playerclient.RemoteEvent) error {
	s.batches <- events
	return nil
}

type scriptedRemote struct {
	mu     sync.Mutex
	pages  []playerclient.RemoteEventPage
	afters []int64
}

func (r *scriptedRemote) PollRemoteEvents(ctx context.Context, sessionID string, after int64, _ time.Duration) (playerclient.RemoteEventPage, error) {
	r.mu.Lock()
	r.afters = append(r.afters, after)
	if sessionID == "remote-one" && len(r.pages) > 0 {
		page := r.pages[0]
		r.pages = r.pages[1:]
		r.mu.Unlock()
		return page, nil
	}
	r.mu.Unlock()
	<-ctx.Done()
	return playerclient.RemoteEventPage{}, ctx.Err()
}

func TestChromiumWebForwardsPolledRemoteEvents(t *testing.T) {
	session := &inputSession{capturingBrowserSession: capturingBrowserSession{alive: true}, batches: make(chan []playerclient.RemoteEvent, 4)}
	launcher := &webLauncher{launches: make(chan WebLaunch, 1), session: session}
	remote := &scriptedRemote{pages: []playerclient.RemoteEventPage{
		{Events: []playerclient.RemoteEvent{{Sequence: 1, Type: "pointer", X: 0.5, Y: 0.25, State: "click"}}, NextSequence: 1},
		{Events: []playerclient.RemoteEvent{{Sequence: 2, Type: "text", Text: "hi"}, {Sequence: 3, Type: "key", Key: "Enter"}}, NextSequence: 3},
	}}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Timeout: 2 * time.Second, Launcher: launcher, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	candidate := Candidate{Kind: release.PresentationWeb, ReleaseDigest: "web-digest", WebURL: "https://example.com/", Remote: &RemoteDescriptor{SessionID: "remote-one", URL: "https://control.example/remote/x", ShowQR: true}}
	if err := adapter.Prepare(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	launch := <-launcher.launches
	if launch.URL != "https://example.com/" || launch.Remote == nil || !launch.Remote.ShowQR {
		t.Fatalf("launch = %#v", launch)
	}
	if err := adapter.Commit(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	status, err := adapter.Current(context.Background())
	if err != nil || !status.Healthy {
		t.Fatalf("status = %#v, %v", status, err)
	}
	var sequences []int64
	for len(sequences) < 3 {
		select {
		case batch := <-session.batches:
			for _, event := range batch {
				sequences = append(sequences, event.Sequence)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("forwarded %v", sequences)
		}
	}
	if err := adapter.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	remote.mu.Lock()
	afters := append([]int64(nil), remote.afters...)
	remote.mu.Unlock()
	if len(afters) < 3 || afters[0] != 0 || afters[1] != 1 || afters[2] != 3 {
		t.Fatalf("poll cursors = %v", afters)
	}
	if !session.stopped {
		t.Fatal("web session was not stopped")
	}
}

// renewingRemote serves one page from each session, then reports the session
// gone; CreateRemoteSession issues the replacement.
type renewingRemote struct {
	mu      sync.Mutex
	polls   []string
	afters  []int64
	served  map[string]bool
	creates []int64
	fail    int
}

func (r *renewingRemote) PollRemoteEvents(ctx context.Context, sessionID string, after int64, _ time.Duration) (playerclient.RemoteEventPage, error) {
	r.mu.Lock()
	r.polls = append(r.polls, sessionID)
	r.afters = append(r.afters, after)
	if !r.served[sessionID] {
		r.served[sessionID] = true
		r.mu.Unlock()
		next := after + 1
		return playerclient.RemoteEventPage{Events: []playerclient.RemoteEvent{{Sequence: next, Type: "key", Key: "Enter"}}, NextSequence: next}, nil
	}
	gone := sessionID == "remote-one"
	r.mu.Unlock()
	if gone {
		return playerclient.RemoteEventPage{}, fmt.Errorf("%w: HTTP 410", playerclient.ErrRemoteSessionGone)
	}
	<-ctx.Done()
	return playerclient.RemoteEventPage{}, ctx.Err()
}

func (r *renewingRemote) CreateRemoteSession(_ context.Context, generation int64) (playerclient.RemoteSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.creates = append(r.creates, generation)
	if r.fail > 0 {
		r.fail--
		return playerclient.RemoteSession{}, errors.New("control plane unavailable")
	}
	return playerclient.RemoteSession{ID: "remote-two", RemoteURL: "https://control.example/remote/two", ShowQR: true, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

type updatingSession struct {
	inputSession
	updates chan RemoteDescriptor
}

func (s *updatingSession) UpdateRemote(_ context.Context, remote RemoteDescriptor) error {
	s.updates <- remote
	return nil
}

type updatingLauncher struct {
	capturingBrowserLauncher
	session *updatingSession
}

func (l *updatingLauncher) LaunchWeb(context.Context, WebLaunch) (BrowserSession, error) {
	return l.session, nil
}

func TestBridgeQRIsSameOriginOnlyAndChangesWithoutPageReload(t *testing.T) {
	adapter := &Chromium{}
	state := &chromiumState{remote: &RemoteDescriptor{URL: "https://c.example/remote/one", ShowQR: true}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adapter.serveRemoteQR(w, r, state)
	}))
	defer server.Close()
	if status, _ := bridgeGet(t, server.URL); status != 404 {
		t.Fatal("off-origin QR request succeeded")
	}
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	response, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	next := func() []byte {
		t.Helper()
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		_, _ = reader.ReadString('\n')
		pixels, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(line, "data: ")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := png.Decode(bytes.NewReader(pixels)); err != nil {
			t.Fatal(err)
		}
		return pixels
	}
	first := next()
	adapter.mu.Lock()
	state.remote = &RemoteDescriptor{URL: "https://c.example/remote/two", ShowQR: true}
	close(state.remoteChanged)
	state.remoteChanged = nil
	adapter.mu.Unlock()
	if bytes.Equal(first, next()) {
		t.Fatal("the bridge is still drawing the previous remote link")
	}
}

func TestAppQRRotatesWithoutInjectingInputOrReloading(t *testing.T) {
	session := &updatingSession{inputSession: inputSession{capturingBrowserSession: capturingBrowserSession{alive: true}}, updates: make(chan RemoteDescriptor, 1)}
	launcher := &updatingLauncher{session: session}
	source := &renewingRemote{served: map[string]bool{}}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: launcher, Remote: source, AppTokens: &appTokens{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	candidate := Candidate{Kind: release.PresentationWeb, ReleaseDigest: "guide", WebURL: "https://example.com/", AppAccess: true, MediaID: "m", Remote: &RemoteDescriptor{SessionID: "remote-one", Generation: 12, ShowQR: true, ExpiresAt: time.Now().Add(400 * time.Millisecond)}}
	if err := adapter.Prepare(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	defer adapter.Stop(ctx)
	select {
	case next := <-session.updates:
		if next.Generation != 12 || !next.ShowQR || next.URL != "https://control.example/remote/two" {
			t.Fatal("overlay did not receive the replacement phone link")
		}
	case <-time.After(time.Second):
		t.Fatal("QR not renewed")
	}
}

func TestChromiumWebRenewsGoneRemoteSession(t *testing.T) {
	session := &updatingSession{inputSession: inputSession{capturingBrowserSession: capturingBrowserSession{alive: true}, batches: make(chan []playerclient.RemoteEvent, 4)}, updates: make(chan RemoteDescriptor, 1)}
	launcher := &updatingLauncher{session: session}
	remote := &renewingRemote{served: map[string]bool{}}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Timeout: 2 * time.Second, Launcher: launcher, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	candidate := Candidate{Kind: release.PresentationWeb, ReleaseDigest: "web-digest", WebURL: "https://example.com/", Remote: &RemoteDescriptor{SessionID: "remote-one", Generation: 7, URL: "https://control.example/remote/one", ShowQR: true}}
	if err := adapter.Prepare(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	defer adapter.Stop(context.Background())
	var sequences []int64
	for len(sequences) < 2 {
		select {
		case batch := <-session.batches:
			for _, event := range batch {
				sequences = append(sequences, event.Sequence)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("forwarded %v", sequences)
		}
	}
	if sequences[0] != 1 || sequences[1] != 2 {
		t.Fatalf("sequences = %v", sequences)
	}
	select {
	case update := <-session.updates:
		if update.SessionID != "remote-two" || update.URL != "https://control.example/remote/two" || !update.ShowQR || update.Generation != 7 {
			t.Fatalf("update = %#v", update)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("QR overlay was not refreshed")
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	// The replacement session is polled with the cursor held before renewal.
	if len(remote.creates) != 1 || remote.creates[0] != 7 || len(remote.polls) < 3 || remote.polls[2] != "remote-two" || remote.afters[2] != 1 {
		t.Fatalf("creates=%v polls=%v afters=%v", remote.creates, remote.polls, remote.afters)
	}
}

type appTokens struct {
	media []string
}

func (a *appTokens) CreateAppToken(_ context.Context, mediaID string) (playerclient.AppToken, error) {
	a.media = append(a.media, mediaID)
	return playerclient.AppToken{Token: "app/token+1", ExpiresAt: time.Now().Add(time.Hour), APIURL: "https://control.example/api/v1"}, nil
}

// startWebCandidate runs a web candidate with an active remote session and
// returns the launch plus the remote poll cursors observed shortly after.
func startWebCandidate(t *testing.T, candidate Candidate, tokens *appTokens) (WebLaunch, *inputSession, *scriptedRemote) {
	t.Helper()
	session := &inputSession{capturingBrowserSession: capturingBrowserSession{alive: true}, batches: make(chan []playerclient.RemoteEvent, 4)}
	launcher := &webLauncher{launches: make(chan WebLaunch, 1), session: session}
	remote := &scriptedRemote{pages: []playerclient.RemoteEventPage{{Events: []playerclient.RemoteEvent{{Sequence: 1, Type: "key", Key: "Enter"}}, NextSequence: 1}}}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Timeout: 2 * time.Second, Launcher: launcher, Remote: remote, AppTokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Kind, candidate.ReleaseDigest = release.PresentationWeb, "web-digest"
	candidate.Remote = &RemoteDescriptor{SessionID: "remote-one", URL: "https://control.example/remote/x", ShowQR: true}
	if err := adapter.Prepare(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Stop(context.Background()) })
	return <-launcher.launches, session, remote
}

func TestChromiumAppAccessPageGetsTokenAndNoNativeInput(t *testing.T) {
	tokens := &appTokens{}
	launch, session, remote := startWebCandidate(t, Candidate{WebURL: "https://apps.example/guide?x=1#view=grid&cuelight-token=stale", AppAccess: true, MediaID: "media-7"}, tokens)
	u, err := url.Parse(launch.URL)
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := url.ParseQuery(u.EscapedFragment())
	if err != nil || u.Host != "apps.example" || u.Path != "/guide" || u.Query().Get("x") != "1" ||
		u.Query().Get("cuelightScreenContext") != `{"version":1,"galleryMode":false,"uiScale":"auto"}` ||
		fragment.Get("view") != "grid" || fragment.Get("cuelight-token") != "app/token+1" || fragment.Get("cuelight-api") != "https://control.example/api/v1" {
		t.Fatalf("app URL = %q", launch.URL)
	}
	if launch.Remote == nil || !launch.Remote.ShowQR || launch.Remote.URL != "https://control.example/remote/x" || strings.Contains(launch.URL, "remote/x") {
		t.Fatal("app QR must be separate from its page URL")
	}
	if len(tokens.media) != 1 || tokens.media[0] != "media-7" {
		t.Fatalf("minted for %v", tokens.media)
	}
	select {
	case batch := <-session.batches:
		t.Fatalf("app page received native input %v", batch)
	case <-time.After(100 * time.Millisecond):
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if len(remote.afters) != 0 {
		t.Fatalf("player polled the app's remote session: %v", remote.afters)
	}
}

func TestWithAppTokenAddsFragmentWhenAbsent(t *testing.T) {
	if got := WithAppToken("https://apps.example/", "t", "https://c.example/api/v1"); got != "https://apps.example/#cuelight-token=t&cuelight-api=https%3A%2F%2Fc.example%2Fapi%2Fv1" {
		t.Fatalf("URL = %q", got)
	}
}

func TestChromiumPlainWebPageIsUnchanged(t *testing.T) {
	webURL := "https://example.com/board#section"
	tokens := &appTokens{}
	launch, session, _ := startWebCandidate(t, Candidate{WebURL: webURL}, tokens)
	if launch.URL != webURL || launch.Remote == nil || len(tokens.media) != 0 {
		t.Fatalf("launch = %#v minted = %v", launch, tokens.media)
	}
	select {
	case <-session.batches:
	case <-time.After(2 * time.Second):
		t.Fatal("plain web page did not receive remote input")
	}
}

func TestChromiumWebRequiresWebLauncher(t *testing.T) {
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: &capturingBrowserLauncher{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Prepare(context.Background(), Candidate{Kind: release.PresentationWeb, ReleaseDigest: "d", WebURL: "https://example.com/"}); err == nil {
		t.Fatal("bridge-only launcher accepted a web candidate")
	}
}

// recordingLauncher records every window the adapter opens, in order.
type recordingLauncher struct {
	mu       sync.Mutex
	opened   []string
	sessions []*capturingBrowserSession
}

func (l *recordingLauncher) open(entry string) BrowserSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	session := &capturingBrowserSession{alive: true}
	l.opened, l.sessions = append(l.opened, entry), append(l.sessions, session)
	return session
}

func (l *recordingLauncher) Launch(_ context.Context, target, _ string) (BrowserSession, error) {
	return l.open("bridge " + target), nil
}

func (l *recordingLauncher) LaunchWeb(_ context.Context, launch WebLaunch) (BrowserSession, error) {
	return l.open("web " + launch.URL), nil
}

type failingScheduleLauncher struct {
	recordingLauncher
	reject bool
}

func (l *failingScheduleLauncher) LaunchWeb(ctx context.Context, launch WebLaunch) (BrowserSession, error) {
	if l.reject {
		return nil, errors.New("window failed to load")
	}
	return l.recordingLauncher.LaunchWeb(ctx, launch)
}

func TestChromiumScheduleHealthTracksSuccessfulLaunches(t *testing.T) {
	launcher := &failingScheduleLauncher{}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: launcher})
	if err != nil {
		t.Fatal(err)
	}
	// Drive the transition directly, independent of clock boundaries. The
	// clock selects B throughout, even when A is the only live window.
	now := time.Now()
	candidate := Candidate{Kind: release.PresentationMediaSchedule, ReleaseDigest: "schedule", WindowStart: now.Add(-2 * time.Hour), WindowEnd: now.Add(time.Hour), Schedule: []ScheduleItem{
		{ID: "a", MediaID: "first", StartsAt: now.Add(-2 * time.Hour), EndsAt: now.Add(-time.Hour), WebURL: "https://example.com/a"},
		{ID: "b", MediaID: "second", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), WebURL: "https://example.com/b"},
	}}
	ctx := t.Context()
	if err := adapter.Prepare(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	defer adapter.Stop(context.Background())
	if err := adapter.Commit(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	launch := func(index int) error {
		return adapter.showScheduleItem(ctx, adapter.current, "", &candidate.Schedule[index])
	}
	check := func(index int, state string) {
		t.Helper()
		status, err := adapter.Health(ctx, candidate)
		item := candidate.Schedule[index]
		if err != nil || status.Healthy != (state == playerclient.ContentStatePlaying) || status.Current == nil ||
			status.Current.State != state || status.Current.ItemID != item.ID || status.Current.MediaID != item.MediaID {
			t.Fatalf("want %s %s, got healthy=%t current=%+v err=%v", item.ID, state, status.Healthy, status.Current, err)
		}
	}
	if err := launch(0); err != nil {
		t.Fatal(err)
	}
	check(0, playerclient.ContentStatePlaying)
	launcher.reject = true
	if err := launch(1); err == nil {
		t.Fatal("expected rejected launch")
	}
	check(0, playerclient.ContentStateStale)
	check(0, playerclient.ContentStateStale)
	launcher.reject = false
	if err := launch(1); err != nil {
		t.Fatal(err)
	}
	check(1, playerclient.ContentStatePlaying)
}

func TestChromiumScheduleShowsWebItemForItsDuration(t *testing.T) {
	clip := cachedMedia(t, "clip")
	source := clip.Path
	launcher := &recordingLauncher{}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Timeout: 2 * time.Second, Launcher: launcher})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	switchAt := now.Add(300 * time.Millisecond)
	candidate := Candidate{Kind: release.PresentationMediaSchedule, ReleaseDigest: "schedule-digest", WindowStart: now.Add(-time.Second), WindowEnd: now.Add(time.Hour), Schedule: []ScheduleItem{
		{ID: "page", MediaID: "media-page", StartsAt: now.Add(-time.Second), EndsAt: switchAt, WebURL: "https://example.com/page"},
		{ID: "clip", MediaID: "media-clip", StartsAt: switchAt, EndsAt: now.Add(time.Hour), Source: source, MediaType: "video/mp4", Fit: "fit", Volume: 50},
	}}
	if err := adapter.Prepare(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	defer adapter.Stop(context.Background())
	status, err := adapter.Health(context.Background(), candidate)
	if err != nil || !status.Healthy || status.Current == nil || status.Current.MediaID != "media-page" {
		t.Fatalf("web item health = %#v, %v", status, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		launcher.mu.Lock()
		opened := slices.Clone(launcher.opened)
		first := launcher.sessions[0]
		launcher.mu.Unlock()
		if len(opened) == 2 {
			if opened[0] != "web https://example.com/page" || !strings.HasPrefix(opened[1], "bridge http://127.0.0.1:") || !strings.HasSuffix(opened[1], "/items/clip.html") {
				t.Fatalf("opened = %v", opened)
			}
			first.mu.Lock()
			stopped := first.stopped
			first.mu.Unlock()
			if !stopped {
				t.Fatal("web item window was not closed at its end")
			}
			page, err := http.Get(strings.TrimPrefix(opened[1], "bridge "))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(page.Body)
			page.Body.Close()
			if page.StatusCode != http.StatusOK || !strings.Contains(string(body), `"source":"/bridge/v1/media/`+clip.Digest+`"`) {
				t.Fatalf("clip page = %d %s", page.StatusCode, body)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("opened = %v", opened)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type mixedLauncher struct {
	capturingBrowserLauncher
	web *capturingBrowserSession
}

func (l *mixedLauncher) LaunchWeb(context.Context, WebLaunch) (BrowserSession, error) {
	return l.web, nil
}

// A desktop node shares one Chromium adapter for media and web, so the web
// candidate's probation must be judged on the pending web state, not on the
// committed media presentation it is replacing.
func TestChromiumWebProbationAfterCommittedMedia(t *testing.T) {
	mediaPath := cachedMedia(t, "image").Path
	launcher := &mixedLauncher{
		capturingBrowserLauncher: capturingBrowserLauncher{target: make(chan string, 1), session: &capturingBrowserSession{alive: true}},
		web:                      &capturingBrowserSession{alive: true},
	}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Timeout: 2 * time.Second, Launcher: launcher})
	if err != nil {
		t.Fatal(err)
	}
	media := Candidate{Kind: release.PresentationMedia, ReleaseDigest: strings.Repeat("a", 64), Source: mediaPath, MediaType: "image/png", Fit: "fill", Volume: 64}
	if err := adapter.Prepare(context.Background(), media); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- adapter.Start(context.Background(), media) }()
	target := <-launcher.target
	ready, err := http.Post(strings.TrimSuffix(target, "/")+"/bridge/v1/ready", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	ready.Body.Close()
	if err := <-startDone; err != nil {
		t.Fatal(err)
	}
	if err := adapter.Commit(context.Background(), media); err != nil {
		t.Fatal(err)
	}
	web := Candidate{Kind: release.PresentationWeb, ReleaseDigest: strings.Repeat("b", 64), WebURL: "https://example.com/"}
	if err := adapter.Prepare(context.Background(), web); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(context.Background(), web); err != nil {
		t.Fatal(err)
	}
	status, err := adapter.Health(context.Background(), web)
	if err != nil || !status.Healthy || status.ReleaseDigest != web.ReleaseDigest {
		t.Fatalf("web probation health = %#v, %v", status, err)
	}
}

func TestHTTPBrowserLauncherWebWindowAndInput(t *testing.T) {
	var created map[string]any
	var input struct {
		Events []playerclient.RemoteEvent `json:"events"`
	}
	var updated map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/windows":
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "w1"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/windows/w1/input":
			_ = json.NewDecoder(r.Body).Decode(&input)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/windows/w1/remote":
			_ = json.NewDecoder(r.Body).Decode(&updated)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	launcher, err := NewHTTPBrowserLauncher(server.URL, "token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	session, err := launcher.LaunchWeb(context.Background(), WebLaunch{URL: "https://example.com/", Remote: &RemoteDescriptor{URL: "https://control.example/r", ShowQR: true}})
	if err != nil {
		t.Fatal(err)
	}
	remote, _ := created["remote"].(map[string]any)
	if created["kind"] != "web" || created["url"] != "https://example.com/" || remote["url"] != "https://control.example/r" || remote["showQr"] != true {
		t.Fatalf("create body = %#v", created)
	}
	if err := session.(BrowserInputSession).SendInput(context.Background(), []playerclient.RemoteEvent{{Sequence: 7, Type: "wheel", DeltaY: 1}}); err != nil {
		t.Fatal(err)
	}
	if len(input.Events) != 1 || input.Events[0].Sequence != 7 {
		t.Fatalf("input = %#v", input)
	}
	if err := session.(BrowserRemoteSession).UpdateRemote(context.Background(), RemoteDescriptor{URL: "https://control.example/r2"}); err != nil {
		t.Fatal(err)
	}
	if updated["url"] != "https://control.example/r2" || updated["showQr"] != false {
		t.Fatalf("remote update = %#v", updated)
	}
}
