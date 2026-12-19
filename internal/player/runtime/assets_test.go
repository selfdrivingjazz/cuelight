package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/player/state"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

const assetNode = "22222222-2222-2222-2222-222222222222"

func testAsset(id int, data string, priority int) appassets.Asset {
	h := sha256.Sum256([]byte(data))
	return appassets.Asset{ID: fmt.Sprintf("33333333-3333-3333-3333-%012d", id), SHA256: hex.EncodeToString(h[:]), MIME: "video/mp4", Bytes: int64(len(data)), Priority: priority}
}

type assetController struct {
	*fakeController
	mu        sync.Mutex
	envelope  *appassets.Envelope
	server    time.Time
	pollErr   error
	gets      []string
	interrupt bool
	badRange  bool
}

func (c *assetController) GetAppAssets(context.Context) (*appassets.Envelope, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.envelope, c.server, c.pollErr
}

func (c *assetController) GetArtifact(_ context.Context, digest string, requested *client.ByteRange, etag string) (client.ArtifactContent, error) {
	data := c.artifacts[digest]
	out := client.ArtifactContent{Size: int64(len(data)), ETag: "artifact-etag"}
	if requested != nil {
		if etag != out.ETag {
			return out, errors.New("unbound resume")
		}
		out.Partial = true
		out.ContentRange = fmt.Sprintf("bytes %d-%d/%d", requested.Start, len(data)-1, len(data))
		if c.badRange {
			out.ContentRange = "bytes 0-1/4"
		}
		out.Size -= requested.Start
		data = data[requested.Start:]
	}
	if c.interrupt {
		data = data[:2]
	}
	c.gets = append(c.gets, string(data))
	out.Body = io.NopCloser(strings.NewReader(string(data)))
	return out, nil
}

func assetHarness(t *testing.T, budget int64) (*harness, *assetController, *assetFeed, appassets.Manifest) {
	t.Helper()
	h, cache := diskHarness(t, budget)
	r := h.runtime
	journal, err := state.Open(filepath.Join(t.TempDir(), "player.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	if err := journal.SetEventProgress(r.epoch, 0, 0); err != nil {
		t.Fatal(err)
	}
	r.config.NodeID = assetNode
	r.config.AppAssetsURL = "http://127.0.0.1:1234/app-assets"
	r.config.Features = append(r.config.Features, "chromium")
	h.controller.envelope, err = release.Sign("web-release", r.config.PublisherKeyID, release.PayloadV1{SchemaVersion: release.SchemaVersion, MinimumProtocolVersion: release.ProtocolV1,
		Presentation: release.Presentation{Kind: release.PresentationWeb, Web: &release.WebPresentation{URL: "https://example.com/guide", AppAccess: true, MediaID: "guide"}}, RequiredFeatures: []string{"chromium"}}, h.private)
	if err != nil {
		t.Fatal(err)
	}
	a := testAsset(1, "abcd", 0)
	h.controller.artifacts = map[string][]byte{a.SHA256: []byte("abcd")}
	ctrl := &assetController{fakeController: h.controller, server: h.clock.Now().UTC()}
	r.deps.Controller, r.deps.Journal = ctrl, journal
	f := &assetFeed{ctx: t.Context(), source: ctrl, journal: journal, cache: cache, capacity: h.capacity, clock: h.clock, config: r.config, bridge: &r.assets,
		generation: 1, digest: h.controller.envelope.Digest, origin: "https://example.com", token: opaqueToken(), verified: make(map[string]os.FileInfo), grants: make(map[string]assetGrant)}
	m := appassets.Manifest{V: 1, Node: assetNode, CredentialEpoch: r.epoch, Generation: 1, ReleaseDigest: f.digest, AppOrigin: f.origin, Revision: 2,
		IssuedAt: ctrl.server, ExpiresAt: ctrl.server.Add(time.Hour), Assets: []appassets.Asset{a}}
	return h, ctrl, f, m
}

func signAssets(t *testing.T, h *harness, m appassets.Manifest) *appassets.Envelope {
	t.Helper()
	e, err := appassets.Sign(m, h.config.PublisherKeyID, h.private)
	if err != nil {
		t.Fatal(err)
	}
	return &e
}

func activateAssets(t *testing.T, h *harness, f *assetFeed, m appassets.Manifest) {
	t.Helper()
	j := h.runtime.deps.Journal
	if _, err := j.AcceptGeneration(uint64(m.Generation), m.ReleaseDigest); err != nil {
		t.Fatal(err)
	}
	if !f.accept(signAssets(t, h, m), m.IssuedAt) {
		t.Fatal("valid manifest rejected")
	}
	f.bridge.live.Store(f)
}

func TestAppAssetBindingAndDurableReplayWatermark(t *testing.T) {
	h, _, f, m := assetHarness(t, 64)
	activateAssets(t, h, f, m)
	for name, mutate := range map[string]func(*appassets.Manifest){
		"node":       func(m *appassets.Manifest) { m.Node = m.CredentialEpoch },
		"epoch":      func(m *appassets.Manifest) { m.CredentialEpoch = m.Node },
		"generation": func(m *appassets.Manifest) { m.Generation++ },
		"release":    func(m *appassets.Manifest) { m.ReleaseDigest = strings.Repeat("0", 64) },
		"origin":     func(m *appassets.Manifest) { m.AppOrigin = "https://other.example" },
		"older":      func(m *appassets.Manifest) { m.Revision-- },
		"conflict":   func(m *appassets.Manifest) { m.Assets = []appassets.Asset{} },
		"expired": func(m *appassets.Manifest) {
			m.IssuedAt = m.IssuedAt.Add(-time.Hour)
			m.ExpiresAt = m.IssuedAt.Add(time.Hour)
		},
	} {
		next := m
		mutate(&next)
		if f.accept(signAssets(t, h, next), m.IssuedAt) {
			t.Fatalf("accepted %s", name)
		}
	}
	forged := signAssets(t, h, m)
	forged.Manifest.Revision++
	if f.accept(forged, m.IssuedAt) || f.accept(signAssets(t, h, m), m.IssuedAt.Add(time.Minute)) {
		t.Fatal("accepted tamper or untrusted clock")
	}
	if f.current.Manifest.Revision != m.Revision {
		t.Fatal("invalid update clobbered last good snapshot")
	}
	// A fresh feed can repeat the exact signed snapshot, but may not roll it
	// back after a process restart or resurrect an explicit withdrawal.
	f.current = nil
	if !f.accept(signAssets(t, h, m), m.IssuedAt) {
		t.Fatal("exact repeat rejected")
	}
	f.withdraw()
	if f.accept(signAssets(t, h, m), m.IssuedAt) {
		t.Fatal("withdrawal replay accepted")
	}
	m.Revision++
	if !f.accept(signAssets(t, h, m), m.IssuedAt) {
		t.Fatal("newer snapshot rejected")
	}
}

func TestAppAssetPriorityDedupeResumeAndPressure(t *testing.T) {
	h, c, f, m := assetHarness(t, 32)
	first := m.Assets[0]
	last, second := testAsset(2, "last", 8), testAsset(3, "next", 2)
	c.artifacts[last.SHA256], c.artifacts[second.SHA256] = []byte("last"), []byte("next")
	m.Assets = []appassets.Asset{last, testAsset(4, "abcd", 9), second, first}
	activateAssets(t, h, f, m)
	prefetch := func() {
		t.Helper()
		if err := f.prefetch(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	h.capacity.free = prefetchReserve
	prefetch()
	if len(c.gets) != 0 {
		t.Fatal("speculative request under pressure")
	}
	h.capacity.free = 1 << 30
	c.interrupt = true
	prefetch()
	if f.resolve(first.ID, first.SHA256) != "" {
		t.Fatal("partial asset resolved")
	}
	c.interrupt, c.badRange = false, true
	prefetch()
	if _, err := f.cache.Stat(first.SHA256); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid Content-Range accepted")
	}
	c.badRange = false
	prefetch()
	prefetch()
	if !slices.Equal(c.gets, []string{"ab", "ne", "la", "cd", "xt", "st", "cd", "xt"}) {
		t.Fatalf("unexpected transfers %v", c.gets)
	}
	if f.resolve(first.ID, first.SHA256) == "" || f.resolve(m.Assets[1].ID, first.SHA256) == "" || f.resolve(last.ID, last.SHA256) != "" {
		t.Fatal("wrong priority/alias/budget result")
	}
}

func bridgeRequest(b http.Handler, token, method, path, body, byteRange string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	if byteRange != "" {
		r.Header.Set("Range", byteRange)
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	return w
}

func TestAppAssetBridgeRangesExactBindingExpiryAndTamper(t *testing.T) {
	h, _, f, m := assetHarness(t, 64)
	activateAssets(t, h, f, m)
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	a := m.Assets[0]
	b := h.runtime.AppAssetsHandler()
	resolve := func(id, digest string) *httptest.ResponseRecorder {
		return bridgeRequest(b, f.token, "POST", "/resolve", fmt.Sprintf(`{"id":%q,"sha256":%q}`, id, digest), "")
	}
	if resolve(a.ID, strings.Repeat("a", 64)).Code != 404 || resolve("other", a.SHA256).Code != 404 {
		t.Fatal("resolved wrong asset")
	}
	var hit struct{ Path string }
	w := resolve(a.ID, a.SHA256)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &hit) != nil || !strings.HasPrefix(hit.Path, "/content/") || strings.Contains(hit.Path, a.SHA256) {
		t.Fatalf("bad resolve: %d %s", w.Code, w.Body)
	}
	if bridgeRequest(b, "other", "GET", hit.Path, "", "").Code != 401 {
		t.Fatal("path worked without launch grant")
	}
	w = bridgeRequest(b, f.token, "GET", hit.Path, "", "bytes=1-2")
	if w.Code != 206 || w.Header().Get("Content-Range") != "bytes 1-2/4" || w.Header().Get("ETag") != `"`+a.SHA256+`"` || w.Body.String() != "bc" {
		t.Fatalf("range: %d %v %q", w.Code, w.Header(), w.Body)
	}
	w = bridgeRequest(b, f.token, "HEAD", hit.Path, "", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != a.MIME || w.Header().Get("Accept-Ranges") != "bytes" || w.Body.Len() != 0 {
		t.Fatal("invalid HEAD")
	}
	h.runtime.reportAssets()
	h.runtime.reportAssets()
	events := h.runtime.events
	if len(events) != 1 || events[0].Type != "app_assets_cache" || events[0].Data["hits"] != int64(1) || events[0].Data["misses"] != int64(2) || events[0].Data["bytesServed"] != int64(2) || events[0].Data["bytesFetched"] != int64(4) {
		t.Fatalf("counters: %v", events)
	}
	obj, err := f.cache.Stat(a.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(obj.Path, []byte("evil"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(obj.Path, m.IssuedAt, m.IssuedAt); err != nil {
		t.Fatal(err)
	}
	if bridgeRequest(b, f.token, "GET", hit.Path, "", "").Code != 404 || resolve(a.ID, a.SHA256).Code != 404 {
		t.Fatal("served modified disk object")
	}
	f.pins = map[string]bool{a.SHA256: true}
	prefetch := func() {
		t.Helper()
		if err := f.prefetch(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	prefetch()
	if data, err := os.ReadFile(obj.Path); err != nil || string(data) != "evil" {
		t.Fatal("replaced pinned rollback file")
	}
	h.runtime.restoreHealthy(1, renderer.Candidate{Kind: release.PresentationWeb, ReleaseDigest: m.ReleaseDigest}, "assignment")
	_, unpin, err := f.cache.OpenPinned(a.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	prefetch()
	if data, err := os.ReadFile(obj.Path); err != nil || string(data) != "evil" {
		t.Fatal("replaced file while a reader was active")
	}
	unpin()
	prefetch()
	if data, err := os.ReadFile(obj.Path); err != nil || string(data) != "abcd" || resolve(a.ID, a.SHA256).Code != 200 {
		t.Fatal("corrupt object not refetched after unpin")
	}
}

func TestAppAssetReprioritizationRefetchesEvictedFile(t *testing.T) {
	h, c, f, m := assetHarness(t, 16)
	a, b := m.Assets[0], testAsset(2, "next", 1)
	c.artifacts[b.SHA256] = []byte("next")
	for i, priority := range []int{0, 2, 0} {
		a.Priority = priority
		m.Assets = []appassets.Asset{a, b}
		m.Revision++
		activateAssets(t, h, f, m)
		if err := f.prefetch(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		want := a
		if i == 1 {
			want = b
		}
		if _, err := f.cache.Stat(want.SHA256); err != nil {
			t.Fatalf("priority %d: %v", priority, err)
		}
	}
	if !slices.Equal(c.gets, []string{"abcd", "next", "abcd"}) {
		t.Fatalf("refetches: %v", c.gets)
	}
}

func TestAppAssetReplacingBytesRevokesOldPath(t *testing.T) {
	h, c, f, m := assetHarness(t, 64)
	activateAssets(t, h, f, m)
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	a := m.Assets[0]
	old := f.resolve(a.ID, a.SHA256)
	h.clock.now = h.clock.now.Add(5 * time.Minute)
	renewed := f.resolve(a.ID, a.SHA256)
	if old == "" || renewed == "" || old == renewed || bridgeRequest(f.bridge, f.token, "GET", old, "", "").Code != 404 {
		t.Fatal("expired path resurrected")
	}
	next := testAsset(1, "next", 0)
	c.artifacts[next.SHA256] = []byte("next")
	m.Assets = []appassets.Asset{next}
	m.Revision++
	if !f.accept(signAssets(t, h, m), h.clock.Now().UTC()) {
		t.Fatal("new revision rejected")
	}
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	path := f.resolve(next.ID, next.SHA256)
	if path == "" || path == renewed || bridgeRequest(f.bridge, f.token, "GET", renewed, "", "").Code != 404 {
		t.Fatal("old path gained access to replacement bytes")
	}
	if w := bridgeRequest(f.bridge, f.token, "GET", path, "", ""); w.Code != 200 || w.Body.String() != "next" {
		t.Fatal("replacement not readable")
	}
}

type assetWindow struct {
	appWindow
	optIn bool
}

func (w *assetWindow) CreateAppToken(ctx context.Context, id string) (client.AppToken, error) {
	token, err := w.appWindow.CreateAppToken(ctx, id)
	token.AppAssets = w.optIn
	token.ServerTime = time.Now().UTC()
	return token, err
}

func TestAppAssetLaunchOfflineRefreshAndReassignment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, _, m := assetHarness(t, 64)
		window := &assetWindow{}
		browser, err := renderer.NewChromium(renderer.ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: window, AppTokens: window})
		if err != nil {
			t.Fatal(err)
		}
		defer browser.Stop(context.Background())
		r := h.runtime
		r.deps.Renderer = browser
		r.deps.Clock = systemClock{}
		r.config.Probation = time.Millisecond
		defer r.stopAssets()
		launch := func(gen int64) *renderer.AppAssetBridge {
			t.Helper()
			a := h.assignment(gen, DeliveryStream)
			a.NodeID, a.PresentationKind = assetNode, release.PresentationWeb
			if err := r.Reconcile(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			return window.launches[len(window.launches)-1].AppAssets
		}
		if launch(1) != nil || r.assets.live.Load() != nil {
			t.Fatal("unconfigured launch received bridge")
		}
		window.optIn = true
		c.server = time.Now().UTC()
		m.IssuedAt, m.ExpiresAt, m.Generation = c.server, c.server.Add(time.Minute), 2
		c.envelope = signAssets(t, h, m)
		descriptor := launch(2)
		if descriptor == nil || descriptor.BaseURL != r.config.AppAssetsURL || !descriptor.Join {
			t.Fatal("no bridge for opted-in launch")
		}
		f := r.assets.live.Load()
		a := m.Assets[0]
		path := f.resolve(a.ID, a.SHA256)
		if path == "" {
			t.Fatal("signed launch did not download asset")
		}
		get := func() int { return bridgeRequest(r.AppAssetsHandler(), descriptor.Token, "GET", path, "", "").Code }
		c.mu.Lock()
		c.pollErr = errors.New("offline")
		c.mu.Unlock()
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if get() != 200 {
			t.Fatal("offline asset vanished before expiry")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if get() != 404 || f.resolve(a.ID, a.SHA256) != "" {
			t.Fatal("expired grant still usable")
		}
		server := time.Now().UTC()
		m.IssuedAt, m.ExpiresAt, m.Revision = server, server.Add(time.Hour), 3
		fresh := signAssets(t, h, m)
		c.mu.Lock()
		c.pollErr, c.server, c.envelope = nil, server, fresh
		c.mu.Unlock()
		time.Sleep(11 * time.Second)
		synctest.Wait()
		path = f.resolve(a.ID, a.SHA256)
		if path == "" || get() != 200 || len(c.gets) != 1 {
			t.Fatal("refresh failed to reuse exact cached asset")
		}
		c.mu.Lock()
		c.envelope = nil
		c.mu.Unlock()
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if get() != 404 {
			t.Fatal("withdrawn path still usable")
		}
		if next := launch(3); next == nil || next.Token == descriptor.Token || get() != 401 {
			t.Fatal("launch survived reassignment")
		}
	})
}
