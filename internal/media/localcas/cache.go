package localcas

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

var ErrCacheFull = errors.New("cache budget exhausted")

// CachePlan describes a single player's next batch of downloads. Required is
// the size of misses only. Pinned includes hits needed by the batch as well
// as any files the renderer may still open. Control's authoritative CAS must
// never be pruned as a cache.
type CachePlan struct {
	Pinned       map[string]bool
	MaxBytes     int64
	Required     int64
	Available    int64
	PartialGrace time.Duration
	Now          time.Time

	// Prefetch names one speculative miss. Priorities are lower-is-better;
	// absent speculative objects are stale. Count saved prefixes only once.
	Prefetch      string
	PrefetchLimit int64
	Priorities    map[string]int
	// Concurrent prefetchers sample usable free space inside admission.
	AvailableNow func() (int64, error)
}

type victim struct {
	digest   string
	size     int64
	when     time.Time
	priority int
	partial  bool
	spec     bool
}

// PrepareCache runs before required player writes. Prune speculative
// objects (including resumable partials) before ordinary unpinned objects.
// A prefetch can never evict ordinary objects or higher/equal priority data.
func (s *Store) PrepareCache(plan CachePlan) error {
	if !s.writes.TryLock() {
		return errors.New("cannot prune cache during a write")
	}
	defer s.writes.Unlock()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.prepareLocked(plan)
}

func (s *Store) prepareLocked(plan CachePlan) error {
	if plan.MaxBytes <= 0 || plan.Required < 0 || plan.Available < 0 || plan.PartialGrace < 0 {
		return errors.New("invalid cache plan")
	}
	for digest := range plan.Pinned {
		if err := ValidateDigest(digest); err != nil {
			return err
		}
	}
	priority, prefetch := plan.Priorities[plan.Prefetch]
	if plan.Prefetch != "" && (!prefetch || ValidateDigest(plan.Prefetch) != nil || plan.Required > plan.PrefetchLimit) {
		return ErrCacheFull
	}
	if plan.Required > plan.MaxBytes {
		return fmt.Errorf("%w: need %d bytes, limit %d", ErrCacheFull, plan.Required, plan.MaxBytes)
	}
	if plan.AvailableNow != nil {
		free, err := plan.AvailableNow()
		if err != nil {
			return err
		}
		plan.Available = free
	}
	staged := make(map[string]fs.FileInfo)
	used, reclaimed, err := s.scanPartials(plan.PartialGrace, plan.Now, staged, s.RemovePartial)
	if err != nil {
		return err
	}
	var victims []victim
	var evictable, speculative int64
	account := func(digest string, info fs.FileInfo, spec, partial bool) {
		used += info.Size()
		if spec {
			speculative += info.Size()
		}
		if plan.Pinned[digest] || s.readers[digest] > 0 || digest == plan.Prefetch {
			return
		}
		rank := -1 // ordinary files are last
		if spec {
			var active bool
			if rank, active = plan.Priorities[digest]; !active {
				rank = 1 << 30
			}
		}
		if prefetch && rank <= priority {
			return
		}
		when := s.usedAt[digest]
		if when.IsZero() {
			when = info.ModTime()
		}
		evictable += info.Size()
		victims = append(victims, victim{digest, info.Size(), when, rank, partial, spec})
	}
	err = filepath.WalkDir(filepath.Join(s.root, "sha256"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		digest := entry.Name()
		canonical, err := s.path(digest)
		if err != nil || canonical != path || !entry.Type().IsRegular() {
			return fmt.Errorf("invalid cache entry %s", path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		prefix, spec := staged[digest]
		if spec {
			delete(staged, digest)
			if prefix.Size() != 0 {
				if os.SameFile(info, prefix) {
					// Recovered between commit and marker replacement.
					if err := s.markPrefetch(digest); err != nil {
						return err
					}
				} else {
					// A required Put superseded an interrupted prefetch.
					if err := os.Remove(s.prefetchPath(digest)); err != nil {
						return err
					}
					spec = false
				}
			}
		}
		account(digest, info, spec, false)
		return nil
	})
	if err != nil {
		return err
	}
	// A growing writer can advance between statfs and the directory scan.
	// Charge its reservation, never infer physical usage from a sparse EOF.
	for digest, reserved := range s.pending {
		delete(staged, digest)
		used += reserved
		speculative += reserved
		plan.Available -= reserved
	}
	for digest, info := range staged {
		if s.readers[digest] > 0 {
			account(digest, info, true, true)
			continue
		}
		// A required miss for this digest supersedes the speculative
		// prefix. Do not charge the next batch for both copies.
		if plan.Now.Sub(info.ModTime()) >= plan.PartialGrace || info.Size() == 0 || (!prefetch && plan.Pinned[digest] && plan.Required > 0) {
			if err := os.Remove(s.prefetchPath(digest)); err != nil {
				return err
			}
			reclaimed += info.Size()
			continue
		}
		if digest == plan.Prefetch {
			plan.Required -= min(info.Size(), plan.Required)
		}
		account(digest, info, true, true)
	}
	need := max(used-(plan.MaxBytes-plan.Required), max(0, plan.Required-plan.Available)-reclaimed)
	if prefetch {
		need = max(need, speculative-(plan.PrefetchLimit-plan.Required))
	}
	if need <= 0 {
		return nil
	}
	if need > evictable {
		return fmt.Errorf("%w: must reclaim %d bytes, only %d unpinned", ErrCacheFull, need, evictable)
	}
	slices.SortFunc(victims, func(a, b victim) int {
		return cmp.Or(cmp.Compare(b.priority, a.priority), a.when.Compare(b.when), cmp.Compare(a.digest, b.digest))
	})
	for _, v := range victims {
		if v.spec {
			if err := os.Remove(s.prefetchPath(v.digest)); err != nil {
				return err
			}
		}
		if !v.partial {
			if err := s.RemoveOrphan(v.digest); err != nil {
				return err
			}
		}
		delete(s.usedAt, v.digest)
		need -= v.size
		if need <= 0 {
			break
		}
	}
	return nil
}
