package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

func diskHarness(t *testing.T, limit int64) (*harness, *localcas.Store) {
	t.Helper()
	h := newHarness(t, []byte("live"), DeliveryCacheThenPlay)
	store, err := localcas.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.runtime.deps.CAS = store
	h.runtime.config.CacheMaxBytes = limit
	return h, store
}

func TestCacheDoesNotRestartOnUnchangedAssignment(t *testing.T) {
	h, _ := diskHarness(t, 8)
	for range 2 {
		if err := h.runtime.Reconcile(t.Context(), h.assignment(1, DeliveryCacheThenPlay)); err != nil {
			t.Fatal(err)
		}
	}
	if h.renderer.starts != 1 || h.controller.downloads != 1 {
		t.Fatalf("unchanged release: starts=%d downloads=%d", h.renderer.starts, h.controller.downloads)
	}
}

func TestCacheEvictionPreservesRollbackAndReusesExactBytes(t *testing.T) {
	h, store := diskHarness(t, 8)
	ctx := context.Background()
	if err := h.runtime.Reconcile(ctx, h.assignment(1, DeliveryCacheThenPlay)); err != nil {
		t.Fatal(err)
	}
	live := h.artifactDigest
	path := h.renderer.current.Path
	partial := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(path))), ".tmp", "upload-stale.partial")
	if err := os.WriteFile(partial, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(partial, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	h.installRelease(t, []byte("fail"), DeliveryCacheThenPlay)
	failed := h.artifactDigest
	h.renderer.failOp, h.renderer.failDigest = "health", h.controller.envelope.Digest
	if err := h.runtime.Reconcile(ctx, h.assignment(2, DeliveryCacheThenPlay)); !errors.Is(err, ErrActivationFailed) || h.renderer.current.Path != path {
		t.Fatalf("rollback to %s: %v", h.renderer.current.Path, err)
	}
	if _, err := os.Stat(partial); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial was not cleaned: %v", err)
	}
	h.installRelease(t, []byte("huge!"), DeliveryCacheThenPlay)
	if err := h.runtime.Reconcile(ctx, h.assignment(3, DeliveryCacheThenPlay)); !errors.Is(err, ErrInsufficientCapacity) || h.controller.downloads != 2 {
		t.Fatalf("impossible replacement: %v, downloads=%d", err, h.controller.downloads)
	}
	h.installRelease(t, []byte("next"), DeliveryCacheThenPlay)
	if err := h.runtime.Reconcile(ctx, h.assignment(4, DeliveryCacheThenPlay)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Stat(failed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed candidate not evicted: %v", err)
	}
	if _, err := store.Stat(live); err != nil {
		t.Fatal(err)
	}
	h.installRelease(t, []byte("live"), DeliveryCacheThenPlay)
	if err := h.runtime.Reconcile(ctx, h.assignment(5, DeliveryCacheThenPlay)); err != nil || h.controller.downloads != 3 || h.renderer.current.Path != path {
		t.Fatalf("return to first media: %v, downloads=%d, path=%s", err, h.controller.downloads, h.renderer.current.Path)
	}
}

func TestRecoveredSchedulePinsUpcomingFiles(t *testing.T) {
	h, store := diskHarness(t, 8)
	candidate := renderer.Candidate{Kind: release.PresentationMediaSchedule, ReleaseDigest: h.controller.envelope.Digest}
	for _, data := range []string{"now!", "soon"} {
		obj, err := store.Put(strings.NewReader(data), "")
		if err != nil {
			t.Fatal(err)
		}
		candidate.Schedule = append(candidate.Schedule, renderer.ScheduleItem{Source: obj.Path})
	}
	h.renderer.current = renderer.Status{ReleaseDigest: candidate.ReleaseDigest, Healthy: true, Candidate: candidate}
	if err := h.runtime.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.installRelease(t, []byte("new"), DeliveryCacheThenPlay)
	if err := h.runtime.Reconcile(context.Background(), h.assignment(2, DeliveryCacheThenPlay)); !errors.Is(err, ErrInsufficientCapacity) || h.controller.downloads != 0 {
		t.Fatalf("schedule pin: %v, downloads=%d", err, h.controller.downloads)
	}
	for _, item := range candidate.Schedule {
		if _, err := os.Stat(item.Source); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlacementPressurePreservesBaseAndActiveUntilExpiry(t *testing.T) {
	h, store := diskHarness(t, 8)
	base, err := store.Put(strings.NewReader("base"), "")
	if err != nil {
		t.Fatal(err)
	}
	old, err := store.Put(strings.NewReader("over"), "")
	if err != nil {
		t.Fatal(err)
	}
	now := h.clock.now
	h.runtime.rememberPlacements([]renderer.Placement{{Content: release.CompositionContent{ArtifactDigest: old.Digest}, ExpiresAt: now.Add(time.Minute)}})
	content := release.CompositionContent{Kind: release.CompositionContentMedia, ArtifactDigest: h.artifactDigest, MediaType: "video/mp4"}
	snapshot := playerclient.PlacementSnapshot{AssignmentID: "assignment", Placements: []playerclient.Placement{placementAt("new", "logo", content, now.Add(2*time.Minute))}}
	apply := func() ([]renderer.Placement, bool) {
		return h.runtime.resolvePlacements(context.Background(), snapshot, "assignment", testComposition(base.Digest), h.clock.now)
	}
	if p, incomplete := apply(); !incomplete || len(p) != 0 || h.controller.downloads != 0 {
		t.Fatal("active overlay or base evicted early")
	}
	h.clock.now = now.Add(time.Minute)
	if p, incomplete := apply(); incomplete || len(p) != 1 || h.controller.downloads != 1 {
		t.Fatal("expired placement did not free space")
	}
	if _, err := store.Stat(base.Digest); err != nil {
		t.Fatal(err)
	}
}
