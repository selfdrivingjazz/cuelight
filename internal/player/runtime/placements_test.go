package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type placementController struct {
	*fakeController
	snapshots chan playerclient.PlacementSnapshot
}

func (c *placementController) GetPlacements(ctx context.Context, _ string, _ time.Duration) (playerclient.PlacementSnapshot, error) {
	select {
	case snapshot := <-c.snapshots:
		return snapshot, nil
	case <-ctx.Done():
		return playerclient.PlacementSnapshot{}, ctx.Err()
	}
}

type appliedPlacements struct {
	digest     string
	placements []renderer.Placement
}

type placementRenderer struct {
	*fakeRenderer
	applied chan appliedPlacements
}

func (r *placementRenderer) ApplyPlacements(_ context.Context, digest string, placements []renderer.Placement) error {
	r.applied <- appliedPlacements{digest: digest, placements: placements}
	return nil
}

func digestOf(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func testComposition(layerDigest string) release.CompositionPresentation {
	return release.CompositionPresentation{ID: "comp", Width: 1920, Height: 1080, Layers: []release.CompositionLayer{
		{ID: "base", Name: "Base", Width: 1920, Height: 1080, Content: &release.CompositionContent{Kind: release.CompositionContentWeb, URL: "https://skylight.example/stream"}},
		{ID: "ticker", Name: "Ticker", Y: 980, Width: 1920, Height: 100, ZIndex: 1, AllowPlacements: true, AllowedKinds: []release.CompositionContentKind{release.CompositionContentText}, MaxTTLSeconds: 600},
		{ID: "logo", Name: "Logo", X: 1700, Width: 200, Height: 200, ZIndex: 2, AllowPlacements: true, AllowedKinds: []release.CompositionContentKind{release.CompositionContentMedia}, MaxTTLSeconds: 600,
			Content: &release.CompositionContent{Kind: release.CompositionContentMedia, ArtifactDigest: layerDigest, MediaType: "video/mp4"}},
	}}
}

func placementAt(id, zone string, content release.CompositionContent, expiresAt time.Time) playerclient.Placement {
	return playerclient.Placement{ID: id, NodeID: "node", AssignmentID: "assignment", ZoneID: zone, Content: content, ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano)}
}

// A committed composition caches its media, starts the independent placement
// feed, applies placements with server-corrected local expiry and cached
// media, and the feed is stopped before any other release is reconciled.
func TestCompositionFeedLifecycle(t *testing.T) {
	h := newHarness(t, []byte("bootstrap"), DeliveryStream)
	layerMedia, placementMedia := []byte("layer-video"), []byte("placement-image")
	layerDigest, placementDigest := digestOf(layerMedia), digestOf(placementMedia)
	composition := testComposition(layerDigest)
	envelope, err := release.Sign("composition-release", "publisher-1", release.PayloadV1{
		SchemaVersion: release.SchemaVersion, MinimumProtocolVersion: release.ProtocolV1,
		Presentation:     release.Presentation{Kind: release.PresentationComposition, Composition: &composition},
		Artifacts:        []release.Artifact{{Digest: layerDigest, Size: int64(len(layerMedia)), MediaType: "video/mp4"}},
		RequiredFeatures: []string{release.FeatureComposition},
	}, h.private)
	if err != nil {
		t.Fatal(err)
	}
	h.controller.envelope = envelope
	h.controller.artifacts = map[string][]byte{layerDigest: layerMedia, placementDigest: placementMedia}
	controller := &placementController{fakeController: h.controller, snapshots: make(chan playerclient.PlacementSnapshot, 1)}
	output := &placementRenderer{fakeRenderer: h.renderer, applied: make(chan appliedPlacements, 4)}
	h.config.Features = append(h.config.Features, release.FeatureComposition)
	h.config.AcceptedMediaTypes = append(h.config.AcceptedMediaTypes, "image/png")
	h.deps.Controller, h.deps.Renderer = controller, output
	runtime, err := New(h.config, h.deps)
	if err != nil {
		t.Fatal(err)
	}

	// Probation advances the fake clock by one second before the feed starts.
	received := h.clock.now.Add(h.config.Probation)
	server := received.Add(-10 * time.Second)
	controller.snapshots <- playerclient.PlacementSnapshot{Revision: "7", AssignmentID: "assignment", ServerTime: server.Format(time.RFC3339Nano), Placements: []playerclient.Placement{
		placementAt("p-text", "ticker", release.CompositionContent{Kind: release.CompositionContentText, Text: "Breaking"}, server.Add(time.Minute)),
		placementAt("p-media", "logo", release.CompositionContent{Kind: release.CompositionContentMedia, ArtifactDigest: placementDigest, MediaType: "image/png"}, server.Add(2*time.Minute)),
		placementAt("p-expired", "ticker", release.CompositionContent{Kind: release.CompositionContentText, Text: "old"}, server.Add(5*time.Second)),
		placementAt("p-base", "base", release.CompositionContent{Kind: release.CompositionContentText, Text: "not allowed"}, server.Add(time.Minute)),
	}}

	assignment := playerclient.Assignment{ID: "assignment", NodeID: "node", ReleaseID: envelope.ID, ReleaseDigest: envelope.Digest, PresentationKind: release.PresentationComposition, DeliveryMode: DeliveryStream, DesiredGeneration: 1}
	if err := runtime.Reconcile(context.Background(), assignment); err != nil {
		t.Fatal(err)
	}
	committed := h.renderer.commits[len(h.renderer.commits)-1]
	if committed.Composition == nil || committed.CompositionMedia[layerDigest] != "/cas/"+layerDigest || h.streamer.opens != 0 {
		t.Fatalf("composition candidate = %#v opens=%d", committed, h.streamer.opens)
	}

	var applied appliedPlacements
	select {
	case applied = <-output.applied:
	case <-time.After(5 * time.Second):
		t.Fatal("placements were not applied")
	}
	if applied.digest != envelope.Digest || len(applied.placements) != 2 {
		t.Fatalf("applied = %#v", applied)
	}
	text, media := applied.placements[0], applied.placements[1]
	// Server clock runs 10s behind: local expiry keeps the absolute TTL.
	if text.ID != "p-text" || !text.ExpiresAt.Equal(received.Add(time.Minute)) {
		t.Fatalf("text placement = %#v, want local expiry %v", text, received.Add(time.Minute))
	}
	if media.ID != "p-media" || media.Source != "/cas/"+placementDigest || !media.ExpiresAt.Equal(received.Add(2*time.Minute)) {
		t.Fatalf("media placement = %#v", media)
	}

	h.installRelease(t, []byte("next-media"), DeliveryStream)
	next := h.assignment(2, DeliveryStream)
	next.ID = "assignment-2"
	if err := runtime.Reconcile(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if runtime.placements != nil {
		t.Fatal("placement feed survived a non-composition release")
	}
	select {
	case extra := <-output.applied:
		t.Fatalf("placements applied after the feed stopped: %#v", extra)
	default:
	}
}

func TestResolvePlacementsIgnoresOtherAssignmentsAndDuplicateZones(t *testing.T) {
	h := newHarness(t, []byte("bootstrap"), DeliveryStream)
	composition := testComposition(digestOf([]byte("layer")))
	now := h.clock.now
	text := release.CompositionContent{Kind: release.CompositionContentText, Text: "hello"}
	snapshot := playerclient.PlacementSnapshot{Revision: "1", AssignmentID: "assignment", ServerTime: now.Format(time.RFC3339Nano), Placements: []playerclient.Placement{
		placementAt("first", "ticker", text, now.Add(time.Minute)),
		placementAt("second", "ticker", text, now.Add(time.Minute)),
		placementAt("missing-zone", "nowhere", text, now.Add(time.Minute)),
	}}
	resolved, incomplete := h.runtime.resolvePlacements(context.Background(), snapshot, "assignment", composition, now)
	if incomplete || len(resolved) != 1 || resolved[0].ID != "first" {
		t.Fatalf("resolved = %#v incomplete=%v", resolved, incomplete)
	}
	snapshot.AssignmentID = "other"
	if resolved, _ := h.runtime.resolvePlacements(context.Background(), snapshot, "assignment", composition, now); len(resolved) != 0 {
		t.Fatalf("placements for another assignment applied: %#v", resolved)
	}
}
