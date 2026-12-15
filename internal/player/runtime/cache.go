package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
)

// A committed candidate remains the rollback target through probation. Use
// its actual local sources, including after renderer recovery; the release
// digest is not an artifact digest. The signed schedule window is finite.
func pinCandidate(pins map[string]bool, candidate renderer.Candidate) {
	pin := func(source string) {
		if filepath.IsAbs(source) {
			digest := filepath.Base(source)
			if localcas.ValidateDigest(digest) == nil {
				pins[digest] = true
			}
		}
	}
	pin(candidate.Source)
	for _, item := range candidate.Schedule {
		pin(item.Source)
	}
	for digest := range candidate.CompositionMedia {
		pins[digest] = true
	}
}

// Only one writer owns the player cache: the placement feed while it runs,
// otherwise the reconciler. stopPlacements joins the feed before a handoff.
func (r *Reconciler) prepareCache(ctx context.Context, pins map[string]bool, required int64) error {
	now := r.deps.Clock.Now()
	for digest, expires := range r.placementMedia {
		if expires.After(now) {
			pins[digest] = true
		}
	}
	free, err := r.deps.Capacity.AvailableBytes(ctx)
	if err != nil {
		return err
	}
	err = r.deps.CAS.PrepareCache(localcas.CachePlan{
		Pinned: pins, MaxBytes: r.config.CacheMaxBytes, Required: required, Available: free,
		PartialGrace: r.config.PartialGrace, Now: now,
	})
	if errors.Is(err, localcas.ErrCacheFull) {
		return fmt.Errorf("%w: %v", ErrInsufficientCapacity, err)
	}
	if err != nil || free >= required {
		return err
	}
	// An open file or another hard link may still occupy disk blocks.
	free, err = r.deps.Capacity.AvailableBytes(ctx)
	if err != nil {
		return err
	}
	if free < required {
		return fmt.Errorf("%w: need %d bytes, have %d", ErrInsufficientCapacity, required, free)
	}
	return nil
}

func (r *Reconciler) rememberPlacements(placements []renderer.Placement) {
	clear(r.placementMedia)
	for _, p := range placements {
		digest := p.Content.ArtifactDigest
		if digest != "" && p.ExpiresAt.After(r.placementMedia[digest]) {
			if r.placementMedia == nil {
				r.placementMedia = make(map[string]time.Time)
			}
			r.placementMedia[digest] = p.ExpiresAt
		}
	}
}
