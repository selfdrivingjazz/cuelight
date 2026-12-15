package localcas

import (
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
}

// PrepareCache reclaims expired partials and evicts oldest unpinned objects
// first. The player serializes batches (including their subsequent Puts).
// Don't race a live Put, even if its partial looks stale after a clock jump.
func (s *Store) PrepareCache(plan CachePlan) error {
	if !s.writes.TryLock() {
		return errors.New("cannot prune cache during a write")
	}
	defer s.writes.Unlock()
	if plan.MaxBytes <= 0 || plan.Required < 0 || plan.Available < 0 || plan.PartialGrace < 0 {
		return errors.New("invalid cache plan")
	}
	for digest := range plan.Pinned {
		if err := ValidateDigest(digest); err != nil {
			return err
		}
	}
	if plan.Required > plan.MaxBytes {
		return fmt.Errorf("%w: need %d bytes, limit %d", ErrCacheFull, plan.Required, plan.MaxBytes)
	}
	used, reclaimed, err := s.scanPartials(plan.PartialGrace, plan.Now, s.RemovePartial)
	if err != nil {
		return err
	}
	type victim struct {
		path string
		size int64
		when time.Time
	}
	var victims []victim
	var evictable int64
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
		used += info.Size()
		if !plan.Pinned[digest] {
			evictable += info.Size()
			victims = append(victims, victim{path, info.Size(), info.ModTime()})
		}
		return nil
	})
	if err != nil {
		return err
	}
	need := max(used-(plan.MaxBytes-plan.Required), max(0, plan.Required-plan.Available)-reclaimed)
	if need <= 0 {
		return nil
	}
	if need > evictable {
		return fmt.Errorf("%w: must reclaim %d bytes, only %d unpinned", ErrCacheFull, need, evictable)
	}
	// WalkDir supplies lexical order, which also breaks timestamp ties.
	slices.SortStableFunc(victims, func(a, b victim) int { return a.when.Compare(b.when) })
	for _, v := range victims {
		if err := os.Remove(v.path); err != nil {
			return err
		}
		need -= v.size
		if need <= 0 {
			break
		}
	}
	return nil
}
