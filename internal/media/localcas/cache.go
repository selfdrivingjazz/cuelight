package localcas

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var ErrCacheFull = errors.New("cache budget exhausted")
var ErrSpaceUnknown = errors.New("free disk space unavailable")

// WriteHeadroom is per writer, in addition to the operator's free-space
// floor. Allow for partial blocks, a new shard, links and marker replacement.
// It is a filesystem allowance, not part of the cache payload ceiling.
const WriteHeadroom int64 = 64 << 10

// CachePlan is only for the player, never control's authoritative CAS.
// Required is the final size of misses, before crediting saved prefixes.
// RequiredFiles also pins a mandatory batch during sequential downloads.
type CachePlan struct {
	Pinned        map[string]bool
	RequiredFiles map[string]int64
	MaxBytes      int64
	Required      int64
	Available     int64
	AvailableNow  func() (int64, error)
	MinFreeBytes  int64
	DiskHeadroom  int64
	// Progress receives incremental bytes rehashed from disk, never network
	// bytes. It runs outside the store lock, including on slow recovery.
	Progress     func(int64)
	PartialGrace time.Duration
	Now          time.Time

	// Prefetch names the growing file. Managed rotations may replace stale
	// ordinary files too. Lower priorities win, independent of read order.
	Prefetch      string
	PrefetchLimit int64
	Priorities    map[string]int
	Managed       bool
	// DiscardPartial starts a fresh progressive transfer at Reserve instead
	// of making a foreground reader wait for recovered bytes to be verified.
	DiscardPartial bool
}

type reservation struct {
	size          int64
	written       atomic.Int64 // bytes charged; includes sparse EOF only until verification
	seek          string       // protected by cacheMu
	headroom      int64
	recoverPrefix int64 // offset before the first hole in an abandoned seek
	recovering    bool  // never expose unverified disk bytes to a progressive reader
}

type CacheFile struct {
	Digest          string
	Bytes           int64
	Partial, Pinned bool
}

type CacheStats struct {
	Used, Reserved, Reclaimed, Protected int64
	Files                                []CacheFile
}

type cacheItem struct {
	CacheFile
	spec     bool
	path     string
	priority int
	when     time.Time
}

// PrepareCache admits a single batch. Don't destroy useful files for an
// impossible request. Maintenance, in contrast, trims as far as pins allow.
func (s *Store) PrepareCache(plan CachePlan) error {
	if !s.writes.TryLock() {
		return errors.New("cannot prune cache during a write")
	}
	defer s.writes.Unlock()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.prepareLocked(plan, nil, false, nil)
}

// MaintainCache reports actual bytes after pruning or clearing. Never count
// an unlink as free disk: another process may have the inode open.
func (s *Store) MaintainCache(plan CachePlan, purge bool) (CacheStats, error) {
	s.writes.Lock()
	defer s.writes.Unlock()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	var stats CacheStats
	err := s.prepareLocked(plan, &stats, purge, nil)
	return stats, err
}

func (s *Store) remainingLocked() int64 {
	var remaining int64
	for _, p := range s.pending {
		remaining += p.size - p.written.Load() + p.headroom
	}
	return remaining
}

func (plan CachePlan) available() (int64, error) {
	free := plan.Available
	if plan.AvailableNow != nil {
		var err error
		if free, err = plan.AvailableNow(); err != nil || free < 0 {
			return 0, ErrSpaceUnknown
		}
	}
	return free - plan.MinFreeBytes, nil
}

func (s *Store) prepareLocked(plan CachePlan, stats *CacheStats, purge bool, incoming *reservation) error {
	if plan.MaxBytes <= 0 || plan.Required < 0 || plan.Available < 0 || plan.MinFreeBytes < 0 || plan.PartialGrace < 0 || plan.DiskHeadroom < 0 {
		return errors.New("invalid cache plan")
	}
	for digest := range plan.Pinned {
		if err := ValidateDigest(digest); err != nil {
			return err
		}
	}
	priority, ranked := plan.Priorities[plan.Prefetch]
	speculative := plan.Prefetch != "" && plan.RequiredFiles[plan.Prefetch] == 0
	if speculative && (!ranked || ValidateDigest(plan.Prefetch) != nil || plan.Required > plan.PrefetchLimit) || plan.Required > plan.MaxBytes {
		return ErrCacheFull
	}
	var overhead int64
	if plan.Prefetch != "" {
		overhead = plan.DiskHeadroom
	} else if plan.Required > 0 {
		overhead = plan.DiskHeadroom * int64(max(1, len(plan.RequiredFiles)))
	}
	// Sample reservations first. Progress between here and statfs can
	// under-admit, but can never make us count the same free byte twice.
	reserved := s.remainingLocked()
	free, spaceErr := plan.available()
	if spaceErr != nil && stats == nil {
		return spaceErr
	}
	items, err := s.inventoryLocked(plan, purge, incoming)
	if err != nil {
		return err
	}
	var used, spec, evictable int64
	var victims []*cacheItem
	discarded := false
	for i := range items {
		item := &items[i]
		digest := item.Digest
		if incoming != nil && plan.DiscardPartial && item.Partial && digest == plan.Prefetch {
			// Reserve excludes live writers, readers and final objects.
			// Do not credit any prefix or sparse EOF against this transfer.
			if err := os.Remove(item.path); err != nil {
				return err
			}
			discarded = true
			continue
		}
		size := item.Bytes
		if p := s.pending[digest]; p != nil {
			size = p.size
		} else if item.Partial && digest != "" {
			if digest == plan.Prefetch || plan.Prefetch == "" && plan.RequiredFiles[digest] > 0 {
				plan.Required -= min(plan.Required, size)
			}
		}
		used += size
		if item.spec {
			spec += size
		}
		if item.Pinned || digest != "" && (digest == plan.Prefetch || plan.RequiredFiles[digest] > 0) {
			continue
		}
		if digest == "" && stats == nil || speculative && !item.spec && !plan.Managed {
			continue
		}
		item.priority = -1
		if item.spec || plan.Managed {
			var active bool
			if item.priority, active = plan.Priorities[digest]; !active {
				item.priority = 1 << 30
			}
		}
		if speculative && item.priority <= priority {
			continue
		}
		evictable += size
		victims = append(victims, item)
	}
	if discarded && plan.AvailableNow != nil {
		// An open descriptor can keep unlinked data allocated. Measure
		// before choosing victims as well as after any further eviction.
		reserved = s.remainingLocked()
		free, err = plan.available()
		if err != nil {
			return err
		}
	}
	need := used - (plan.MaxBytes - plan.Required)
	if speculative {
		need = max(need, spec-(plan.PrefetchLimit-plan.Required))
	}
	if spaceErr == nil && (plan.Required > 0 || reserved > 0 || stats != nil || overhead > 0) {
		need = max(need, plan.Required+reserved+overhead-free)
	}
	if stats == nil && need > evictable {
		return fmt.Errorf("%w: must reclaim %d bytes, only %d unpinned", ErrCacheFull, need, evictable)
	}
	if !purge && need > 0 {
		slices.SortFunc(victims, func(a, b *cacheItem) int {
			return cmp.Or(cmp.Compare(b.priority, a.priority), a.when.Compare(b.when), cmp.Compare(a.Digest, b.Digest))
		})
	}
	var dirs map[string]bool
	if purge {
		dirs = make(map[string]bool)
	}
	for _, v := range victims {
		if !purge && need <= 0 {
			break
		}
		// Keep the marker until the canonical name is gone. A crash in
		// between leaves only an empty orphan, never unclassified data.
		if err := os.Remove(v.path); err != nil {
			return err
		}
		if purge {
			dirs[filepath.Dir(v.path)] = true
		}
		if v.spec && !v.Partial {
			if err := os.Remove(s.prefetchPath(v.Digest)); err != nil {
				return err
			}
		}
		delete(s.usedAt, v.Digest)
		need -= v.Bytes
		if stats != nil {
			stats.Reclaimed += v.Bytes
		}
		v.path = ""
	}
	if purge {
		dirs[filepath.Join(s.root, ".tmp")] = true
		for dir := range dirs {
			if err := syncDirectory(dir); err != nil {
				return err
			}
		}
	}
	if stats != nil {
		stats.Files = make([]CacheFile, 0, len(items))
		for _, item := range items {
			if item.path == "" {
				continue
			}
			stats.Used += item.Bytes
			if item.Pinned {
				stats.Protected += item.Bytes
			}
			if p := s.pending[item.Digest]; p != nil {
				stats.Reserved += p.size - item.Bytes
			}
			if item.Digest != "" {
				stats.Files = append(stats.Files, item.CacheFile)
			}
		}
		if purge {
			return nil
		}
		if need > 0 {
			return ErrCacheFull
		}
	}
	if plan.AvailableNow != nil {
		reserved = s.remainingLocked()
		free, err = plan.available()
		if err != nil {
			return err
		}
		if free < reserved+plan.Required+overhead && (stats != nil || plan.Prefetch != "" || plan.Required > 0 || overhead > 0) {
			return ErrCacheFull
		}
	}
	return nil
}

// inventoryLocked recovers interrupted commits and sparse transfers before
// accounting. Never infer an extent from a hole or count a hard link twice.
func (s *Store) inventoryLocked(plan CachePlan, purge bool, incoming *reservation) ([]cacheItem, error) {
	var items []cacheItem
	add := func(path, digest string, info fs.FileInfo, partial, spec bool) {
		p := s.pending[digest]
		pinned := p != nil || s.readers[digest] > 0 || !partial && plan.Pinned[digest]
		size := info.Size()
		if p != nil {
			size = p.written.Load()
		}
		when := s.usedAt[digest]
		if when.IsZero() {
			when = info.ModTime()
		}
		items = append(items, cacheItem{CacheFile: CacheFile{digest, size, partial, pinned}, spec: spec, path: path, when: when})
	}
	root := filepath.Join(s.root, ".tmp")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	staged := make(map[string]fs.FileInfo)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return nil, errors.New("invalid temporary cache entry")
		}
		path := filepath.Join(root, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if suffix, ok := strings.CutPrefix(entry.Name(), seekPrefix); ok {
			digest, raw, _ := strings.Cut(suffix, "-")
			if ValidateDigest(digest) == nil {
				if p := s.pending[digest]; p != nil && p.seek == path {
					add(path, digest, info, true, true)
					continue
				}
				if staged[digest] != nil || plan.RequiredFiles[digest] > 0 && info.Size() > plan.RequiredFiles[digest] && s.readers[digest] == 0 {
					if err := os.Remove(path); err != nil {
						return nil, err
					}
					continue
				}
				// Never hash on inventory, including the first pre-assignment
				// report. Charge abandoned sparse EOF conservatively. Only a
				// matching admission may attempt recovery, outside all locks.
				if incoming == nil || plan.Prefetch != digest || plan.DiscardPartial {
					add(path, digest, info, true, true)
					continue
				}
				prefix, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || prefix < 0 || prefix > min(info.Size(), plan.Required) {
					prefix = 0
				}
				if info.Size() == plan.Required {
					// Preserve the seek boundary through declined joins,
					// failed admissions and interrupted verification.
					incoming.seek, incoming.recoverPrefix = path, prefix
					add(path, digest, info, true, true)
					continue
				}
				if err := os.Truncate(path, prefix); err != nil {
					return nil, err
				}
				if err := os.Rename(path, s.prefetchPath(digest)); err != nil {
					return nil, err
				}
				info, err = os.Stat(s.prefetchPath(digest))
				if err != nil {
					return nil, err
				}
				staged[digest] = info
				continue
			}
		}
		if digest, ok := strings.CutPrefix(entry.Name(), prefetchPrefix); ok && ValidateDigest(digest) == nil {
			staged[digest] = info
			continue
		}
		if !purge && plan.Now.Sub(info.ModTime()) >= plan.PartialGrace {
			if err := os.Remove(path); err != nil {
				return nil, err
			}
			continue
		}
		add(path, "", info, true, false)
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
					// A full filesystem may not even have a free inode for
					// a marker. Unlink the duplicate name so the canonical
					// file can still be cleared or evicted.
					if err := s.markPrefetch(digest); errors.Is(err, syscall.ENOSPC) {
						if err := os.Remove(s.prefetchPath(digest)); err != nil {
							return err
						}
						spec = false
					} else if err != nil {
						return err
					}
				} else {
					if err := os.Remove(s.prefetchPath(digest)); err != nil {
						return err
					}
					spec = false
				}
			}
		}
		add(path, digest, info, false, spec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for digest, info := range staged {
		path := s.prefetchPath(digest)
		// Resumable files can survive a long outage. Stale prefixes are
		// still first in line for eviction under pressure.
		expected := plan.RequiredFiles[digest]
		if incoming != nil && digest == plan.Prefetch {
			expected = plan.Required
		}
		if s.pending[digest] == nil && s.readers[digest] == 0 && (info.Size() == 0 || expected > 0 && info.Size() > expected) {
			if err := os.Remove(path); err != nil {
				return nil, err
			}
			continue
		}
		add(path, digest, info, true, true)
	}
	return items, nil
}
