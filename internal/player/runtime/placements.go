package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// PlacementSource is the optional controller surface for the zone placement
// long-poll feed (GET /player/placements).
type PlacementSource interface {
	GetPlacements(context.Context, string, time.Duration) (playerclient.PlacementSnapshot, error)
}

// placementPollWait is the server-side long-poll window of the feed.
const placementPollWait = 25 * time.Second

// maxPlacementEvents bounds feed diagnostics buffered between flushes.
const maxPlacementEvents = 32

// placementFeed is the goroutine applying placements to one committed
// composition. It runs independently of assignment reconciliation and is
// replaced or stopped whenever the active candidate changes.
type placementFeed struct {
	assignmentID  string
	releaseDigest string
	cancel        context.CancelFunc
	done          chan struct{}
}

// placementDiagnostics carries feed events to the runtime goroutine, which
// alone owns the event journal.
type placementDiagnostics struct {
	mu     sync.Mutex
	events []ExternalEvent
}

func (d *placementDiagnostics) add(kind string, data map[string]any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.events) == maxPlacementEvents {
		d.events = d.events[1:]
	}
	d.events = append(d.events, ExternalEvent{Type: kind, Data: data})
}

func (d *placementDiagnostics) drain() []ExternalEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	events := d.events
	d.events = nil
	return events
}

// syncPlacements runs the placement feed for a committed composition and
// stops it for every other candidate. An unchanged binding keeps its feed.
func (r *Reconciler) syncPlacements(assignmentID string, candidate renderer.Candidate) {
	source, sourceOK := r.deps.Controller.(PlacementSource)
	target, targetOK := r.deps.Renderer.(renderer.PlacementRenderer)
	if candidate.Kind != release.PresentationComposition || candidate.Composition == nil || assignmentID == "" || !sourceOK || !targetOK {
		r.stopPlacements()
		return
	}
	if r.placements != nil && r.placements.assignmentID == assignmentID && r.placements.releaseDigest == candidate.ReleaseDigest {
		return
	}
	r.stopPlacements()
	ctx, cancel := context.WithCancel(context.Background())
	feed := &placementFeed{assignmentID: assignmentID, releaseDigest: candidate.ReleaseDigest, cancel: cancel, done: make(chan struct{})}
	r.placements = feed
	composition := *candidate.Composition
	go func() {
		defer close(feed.done)
		r.runPlacements(ctx, source, target, assignmentID, candidate.ReleaseDigest, composition)
	}()
}

// stopPlacements cancels the feed and waits for it, so no placement update
// reaches the renderer after the caller moves on.
func (r *Reconciler) stopPlacements() {
	if r.placements == nil {
		return
	}
	feed := r.placements
	r.placements = nil
	feed.cancel()
	<-feed.done
	r.placementMu.Lock()
	r.placementPending = nil
	r.placementMu.Unlock()
}

func (r *Reconciler) runPlacements(ctx context.Context, source PlacementSource, target renderer.PlacementRenderer, assignmentID, releaseDigest string, composition release.CompositionPresentation) {
	after, applied := "", ""
	backoff := r.config.ReconnectMinimum
	retry := func() bool {
		if err := r.deps.Clock.Sleep(ctx, backoff); err != nil {
			return false
		}
		backoff = nextBackoff(backoff, r.config.ReconnectMaximum)
		return true
	}
	for ctx.Err() == nil {
		snapshot, err := source.GetPlacements(ctx, after, placementPollWait)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// Offline: the renderer keeps current placements and expires
			// them locally.
			if !retry() {
				return
			}
			continue
		}
		received := r.deps.Clock.Now()
		if snapshot.Revision == applied {
			after = snapshot.Revision
			backoff = r.config.ReconnectMinimum
			continue
		}
		placements, incomplete := r.resolvePlacements(ctx, snapshot, assignmentID, composition, received)
		if ctx.Err() != nil {
			return
		}
		if err := target.ApplyPlacements(ctx, releaseDigest, placements); err != nil {
			if ctx.Err() != nil || errors.Is(err, renderer.ErrPlacementTarget) {
				return
			}
			r.placementDiagnostics.add("placements_apply_failed", map[string]any{"revision": snapshot.Revision, "reason": err.Error()})
			if !retry() {
				return
			}
			continue
		}
		r.rememberPlacements(placements)
		if incomplete {
			// Fetch the same snapshot again to retry media that failed.
			if !retry() {
				return
			}
			continue
		}
		after, applied = snapshot.Revision, snapshot.Revision
		backoff = r.config.ReconnectMinimum
	}
}

// resolvePlacements validates a snapshot against the composition, converts
// absolute server expiry to the local clock, and materializes media in the
// cache. incomplete reports placements skipped by retryable failures.
func (r *Reconciler) resolvePlacements(ctx context.Context, snapshot playerclient.PlacementSnapshot, assignmentID string, composition release.CompositionPresentation, received time.Time) ([]renderer.Placement, bool) {
	resolved := make([]renderer.Placement, 0, len(snapshot.Placements))
	if snapshot.AssignmentID != assignmentID {
		// Control already moved on; the assignment poll will follow.
		return resolved, false
	}
	offset := time.Duration(0)
	if serverTime, err := time.Parse(time.RFC3339Nano, snapshot.ServerTime); err == nil {
		offset = received.Sub(serverTime)
	}
	incomplete := false
	zones := make(map[string]struct{}, len(snapshot.Placements))
	var pins map[string]bool
	for _, placement := range snapshot.Placements {
		expiresAt, err := time.Parse(time.RFC3339Nano, placement.ExpiresAt)
		if err != nil {
			r.placementDiagnostics.add("placement_rejected", map[string]any{"placementId": placement.ID, "reason": "invalid expiresAt"})
			continue
		}
		local := expiresAt.Add(offset)
		if !local.After(received) {
			continue
		}
		if err := validatePlacement(placement, assignmentID, composition); err != nil {
			r.placementDiagnostics.add("placement_rejected", map[string]any{"placementId": placement.ID, "reason": err.Error()})
			continue
		}
		if _, duplicate := zones[placement.ZoneID]; duplicate {
			r.placementDiagnostics.add("placement_rejected", map[string]any{"placementId": placement.ID, "reason": "zone already has a placement"})
			continue
		}
		item := renderer.Placement{ID: placement.ID, ZoneID: placement.ZoneID, Content: placement.Content, ExpiresAt: local}
		if placement.Content.Kind == release.CompositionContentMedia {
			if len(r.config.AcceptedMediaTypes) > 0 && !slices.Contains(r.config.AcceptedMediaTypes, placement.Content.MediaType) {
				r.placementDiagnostics.add("placement_rejected", map[string]any{"placementId": placement.ID, "reason": "unsupported media type"})
				continue
			}
			if pins == nil {
				pins = make(map[string]bool)
				for _, layer := range composition.Layers {
					if layer.Content != nil && layer.Content.Kind == release.CompositionContentMedia {
						pins[layer.Content.ArtifactDigest] = true
					}
				}
				for _, p := range snapshot.Placements {
					if p.Content.Kind == release.CompositionContentMedia && localcas.ValidateDigest(p.Content.ArtifactDigest) == nil {
						pins[p.Content.ArtifactDigest] = true
					}
				}
			}
			r.placementMu.Lock()
			r.placementPending = pins
			r.placementMu.Unlock()
			object, err := r.cachePlacementMedia(ctx, placement.Content.ArtifactDigest, pins)
			if err != nil {
				if ctx.Err() != nil {
					return resolved, true
				}
				incomplete = true
				r.placementDiagnostics.add("placement_media_failed", map[string]any{"placementId": placement.ID, "reason": err.Error()})
				continue
			}
			item.Source = object.Path
		}
		zones[placement.ZoneID] = struct{}{}
		resolved = append(resolved, item)
	}
	return resolved, incomplete
}

func validatePlacement(placement playerclient.Placement, assignmentID string, composition release.CompositionPresentation) error {
	if placement.ID == "" || placement.AssignmentID != assignmentID {
		return errors.New("placement is not bound to the active assignment")
	}
	layer, ok := composition.Layer(placement.ZoneID)
	if !ok {
		return fmt.Errorf("zone %q is not in the composition", placement.ZoneID)
	}
	if !layer.AllowPlacements || !slices.Contains(layer.AllowedKinds, placement.Content.Kind) {
		return fmt.Errorf("zone %q does not accept %q content", placement.ZoneID, placement.Content.Kind)
	}
	return release.ValidateCompositionContent(placement.Content, true)
}

// cachePlacementMedia returns the committed cache object for digest,
// downloading it through the authenticated artifact API when missing.
func (r *Reconciler) cachePlacementMedia(ctx context.Context, digest string, pins map[string]bool) (localcas.Object, error) {
	if object, err := r.cachedObject(ctx, digest); err == nil && object.Digest == digest && object.Path != "" {
		return object, nil
	}
	metadata, err := r.deps.Controller.HeadArtifact(ctx, digest)
	if err != nil {
		return localcas.Object{}, err
	}
	if metadata.Size <= 0 {
		return localcas.Object{}, ErrReleaseBinding
	}
	plan, err := r.prepareCache(ctx, pins, map[string]int64{digest: metadata.Size}, metadata.Size)
	if err != nil {
		return localcas.Object{}, err
	}
	object, err := r.download(ctx, release.Artifact{Digest: digest, Size: metadata.Size}, metadata, plan)
	if err != nil {
		return localcas.Object{}, err
	}
	if object.Path == "" {
		return localcas.Object{}, errors.New("CAS committed object has no renderer path")
	}
	return object, nil
}
