package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"syscall"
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

func (r *Reconciler) pinPlacementsLocked(pins map[string]bool, now time.Time) {
	maps.Copy(pins, r.placementPending)
	for digest, expires := range r.placementMedia {
		if expires.After(now) {
			pins[digest] = true
		}
	}
}

func (r *Reconciler) cacheFailure(err error) error {
	if errors.Is(err, localcas.ErrCacheFull) || errors.Is(err, localcas.ErrSpaceUnknown) || errors.Is(err, syscall.ENOSPC) {
		r.assets.control.record(err)
		return fmt.Errorf("%w: %w", ErrInsufficientCapacity, err)
	}
	return err
}

// Allow a signed stream fallback as for any capacity failure, but a missing
// policy, unlike a full disk, has a definite retry trigger on the next sync.
var errCachePolicyPending = fmt.Errorf("%w: waiting for cache policy", ErrInsufficientCapacity)

func (r *Reconciler) prepareCache(ctx context.Context, pins map[string]bool, files map[string]int64, required int64) (localcas.CachePlan, error) {
	if r.unknownPlayback {
		// No trustworthy pin set: don't try to make room by unlinking.
		return localcas.CachePlan{}, ErrInsufficientCapacity
	}
	now := r.deps.Clock.Now()
	pins = maps.Clone(pins)
	r.placementMu.Lock()
	r.pinPlacementsLocked(pins, now)
	r.placementMu.Unlock()
	p := r.cachePolicy()
	plan := localcas.CachePlan{
		Pinned: pins, MaxBytes: p.MaxBytes, Required: required, RequiredFiles: files,
		MinFreeBytes: p.MinFreeBytes, PartialGrace: r.config.PartialGrace, Now: now,
		AvailableNow: func() (int64, error) { return r.deps.Capacity.AvailableBytes(ctx) },
	}
	if _, managed := r.deps.Controller.(cacheController); managed {
		if p.MaxBytes <= 0 {
			return plan, errCachePolicyPending
		}
		plan.DiskHeadroom = localcas.WriteHeadroom
	}
	free, err := plan.AvailableNow()
	if err != nil || free < 0 {
		return plan, r.cacheFailure(localcas.ErrSpaceUnknown)
	}
	plan.Available = free
	return plan, r.cacheFailure(r.deps.CAS.PrepareCache(plan))
}

// A restart invalidates all in-memory verification, including for a file
// originally prefetched by an app and later assigned directly.
func (r *Reconciler) cachedObject(ctx context.Context, digest string) (localcas.Object, error) {
	disk, ok := r.deps.CAS.(*localcas.Store)
	if !ok {
		return r.deps.CAS.Stat(digest)
	}
	file, release, err := disk.OpenPinned(digest)
	if err != nil {
		return localcas.Object{}, err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	before, err := file.Stat()
	if err != nil {
		return localcas.Object{}, err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, cancellableReader{ctx, file}); err != nil {
		return localcas.Object{}, err
	}
	info, err := file.Stat()
	if err != nil || !sameObject(before, info) {
		return localcas.Object{}, ErrReleaseBinding
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		if r.unknownPlayback {
			return localcas.Object{}, ErrReleaseBinding
		}
		pins := make(map[string]bool)
		r.placementMu.Lock()
		pinCandidate(pins, r.lkg)
		for d, expires := range r.placementMedia {
			if expires.After(r.deps.Clock.Now()) {
				pins[d] = true
			}
		}
		r.placementMu.Unlock()
		release()
		release = nil
		if err := disk.DiscardCorrupt(digest, info, pins); err != nil {
			return localcas.Object{}, err
		}
		return localcas.Object{}, os.ErrNotExist
	}
	return localcas.Object{Digest: digest, Size: info.Size(), Path: file.Name()}, nil
}

func (r *Reconciler) rememberPlacements(placements []renderer.Placement) {
	r.placementMu.Lock()
	defer r.placementMu.Unlock()
	r.placementPending = nil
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
