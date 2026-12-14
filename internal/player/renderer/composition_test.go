package renderer

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type compositionSession struct {
	mu         sync.Mutex
	placements [][]CompositionPlacementSpec
	stopped    bool
}

func (s *compositionSession) Alive(context.Context) (bool, error) { return true, nil }
func (s *compositionSession) Stop(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	return nil
}
func (s *compositionSession) SetPlacements(_ context.Context, placements []CompositionPlacementSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.placements = append(s.placements, placements)
	return nil
}

type compositionLauncher struct {
	launches []CompositionLaunch
	session  *compositionSession
}

func (l *compositionLauncher) Launch(context.Context, string, string) (BrowserSession, error) {
	return nil, errors.New("bridge launch not expected")
}
func (l *compositionLauncher) LaunchComposition(_ context.Context, launch CompositionLaunch) (BrowserSession, error) {
	l.launches = append(l.launches, launch)
	l.session = &compositionSession{}
	return l.session, nil
}

func bridgeGet(t *testing.T, target string) (int, string) {
	t.Helper()
	response, err := http.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// Placements reach the live composition output without relaunching it; media
// is served only through the loopback bridge and only while referenced.
func TestChromiumCompositionAppliesPlacementsWithoutRelaunch(t *testing.T) {
	root := t.TempDir()
	layerDigest, placementDigest := strings.Repeat("a", 64), strings.Repeat("b", 64)
	layerPath, placementPath := filepath.Join(root, "layer"), filepath.Join(root, "placement")
	if err := os.WriteFile(layerPath, []byte("layer-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(placementPath, []byte("placement-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	launcher := &compositionLauncher{}
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: root, Launcher: launcher, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	composition := release.CompositionPresentation{ID: "comp", Width: 1920, Height: 1080, Layers: []release.CompositionLayer{
		{ID: "base", Name: "Base", Width: 1920, Height: 1080, Content: &release.CompositionContent{Kind: release.CompositionContentMedia, ArtifactDigest: layerDigest, MediaType: "video/mp4"}},
		{ID: "zone", Name: "Zone", Width: 400, Height: 400, ZIndex: 1, AllowPlacements: true, AllowedKinds: []release.CompositionContentKind{release.CompositionContentMedia, release.CompositionContentText}, MaxTTLSeconds: 60},
	}}
	candidate := Candidate{Kind: release.PresentationComposition, ReleaseDigest: strings.Repeat("c", 64), Composition: &composition, CompositionMedia: map[string]string{layerDigest: layerPath}}
	ctx := context.Background()
	if err := adapter.Prepare(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Commit(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Stop(context.Background()) })
	if status, err := adapter.Health(ctx, candidate); err != nil || !status.Healthy {
		t.Fatalf("health = %#v %v", status, err)
	}
	layerURL := launcher.launches[0].Layers[0].Content.MediaURL
	if code, body := bridgeGet(t, layerURL); code != http.StatusOK || body != "layer-bytes" || !strings.HasPrefix(layerURL, "http://127.0.0.1:") {
		t.Fatalf("layer media %s = %d %q", layerURL, code, body)
	}

	expires := time.Now().Add(time.Minute)
	err = adapter.ApplyPlacements(ctx, candidate.ReleaseDigest, []Placement{{ID: "p1", ZoneID: "zone", Source: placementPath, ExpiresAt: expires,
		Content: release.CompositionContent{Kind: release.CompositionContentMedia, ArtifactDigest: placementDigest, MediaType: "image/png"}}})
	if err != nil {
		t.Fatal(err)
	}
	sent := launcher.session.placements[0]
	if len(launcher.launches) != 1 || len(sent) != 1 || sent[0].ZoneID != "zone" || !sent[0].Content.Muted || !sent[0].ExpiresAt.Equal(expires.UTC().Truncate(time.Millisecond)) {
		t.Fatalf("launches=%d placements=%#v", len(launcher.launches), sent)
	}
	placementURL := sent[0].Content.MediaURL
	if code, body := bridgeGet(t, placementURL); code != http.StatusOK || body != "placement-bytes" {
		t.Fatalf("placement media = %d %q", code, body)
	}

	if err := adapter.ApplyPlacements(ctx, candidate.ReleaseDigest, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := bridgeGet(t, placementURL); code != http.StatusNotFound {
		t.Fatalf("cleared placement media still served: %d", code)
	}
	if code, _ := bridgeGet(t, layerURL); code != http.StatusOK {
		t.Fatalf("default media lost after clearing placements: %d", code)
	}
	for name, placements := range map[string][]Placement{
		"closed zone": {{ID: "p2", ZoneID: "base", Content: release.CompositionContent{Kind: release.CompositionContentText, Text: "x"}}},
		"wrong kind":  {{ID: "p3", ZoneID: "zone", Content: release.CompositionContent{Kind: release.CompositionContentWeb, URL: "https://example.com"}}},
	} {
		if err := adapter.ApplyPlacements(ctx, candidate.ReleaseDigest, placements); err == nil {
			t.Fatalf("%s placement accepted", name)
		}
	}
	if err := adapter.ApplyPlacements(ctx, strings.Repeat("d", 64), nil); !errors.Is(err, ErrPlacementTarget) {
		t.Fatalf("placements for another release = %v", err)
	}
	if err := adapter.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := adapter.ApplyPlacements(ctx, candidate.ReleaseDigest, nil); !errors.Is(err, ErrPlacementTarget) {
		t.Fatalf("placements after stop = %v", err)
	}
}

func TestChromiumCompositionRequiresDesktopRenderer(t *testing.T) {
	adapter, err := NewChromium(ChromiumConfig{RuntimeRoot: t.TempDir(), Launcher: &webLauncher{}})
	if err != nil {
		t.Fatal(err)
	}
	composition := release.CompositionPresentation{ID: "comp", Width: 10, Height: 10, Layers: []release.CompositionLayer{{ID: "z", Name: "Z", Width: 10, Height: 10}}}
	if err := adapter.Prepare(context.Background(), Candidate{Kind: release.PresentationComposition, ReleaseDigest: "d", Composition: &composition}); err == nil {
		t.Fatal("non-desktop launcher accepted a composition")
	}
}
