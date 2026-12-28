package runtime

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/state"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

type cacheController interface {
	SyncCache(context.Context, protocol.CacheReport) (protocol.CachePolicy, error)
}

type clearJournal interface {
	LastCacheLimits() (state.CacheLimits, error)
	RecordCacheLimits(state.CacheLimits) error
	LastCacheClear() (state.CacheClear, error)
	RecordCacheClear(state.CacheClear) error
}

// One policy per node, shared by the reconciler, placement feed and every
// app launch. Only the runtime goroutine applies policy and records clears.
type cacheControl struct {
	policy     atomic.Pointer[protocol.CachePolicy]
	limits     atomic.Pointer[state.CacheLimits]
	lastError  atomic.Pointer[string]
	localLimit int64
	startAfter time.Time
	cleared    state.CacheClear
}

func (c *cacheControl) record(err error) {
	var reason string
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		return
	case errors.Is(err, localcas.ErrSpaceUnknown):
		reason = "Free disk space unavailable"
	case errors.Is(err, localcas.ErrCacheFull), errors.Is(err, ErrInsufficientCapacity):
		reason = "Not enough cache space"
	case errors.Is(err, syscall.ENOSPC):
		reason = "Disk full"
	default:
		reason = "Cache update failed"
	}
	c.lastError.Store(&reason)
}

func (r *Reconciler) cachePolicy() protocol.CachePolicy {
	if p := r.assets.control.policy.Load(); p != nil {
		return *p
	}
	if _, managed := r.deps.Controller.(cacheController); managed {
		if last := r.assets.control.limits.Load(); last != nil {
			return protocol.CachePolicy{MaxBytes: last.MaxBytes, MinFreeBytes: last.MinFreeBytes}
		}
		return protocol.CachePolicy{}
	}
	return protocol.CachePolicy{MaxBytes: r.config.CacheMaxBytes, Enabled: true}
}

func (r *Reconciler) cacheInventory(ctx context.Context, disk *localcas.Store, p protocol.CachePolicy, purge bool) (localcas.CacheStats, error) {
	pins := make(map[string]bool)
	pinCandidate(pins, r.lkg)
	now := r.deps.Clock.Now()
	// A placement starting between the pin snapshot and unlink must not
	// observe a hit and install a path we are about to remove.
	r.placementMu.Lock()
	defer r.placementMu.Unlock()
	r.pinPlacementsLocked(pins, now)
	plan := localcas.CachePlan{Pinned: pins, MaxBytes: p.MaxBytes, MinFreeBytes: p.MinFreeBytes, Now: now,
		PartialGrace: r.config.PartialGrace, AvailableNow: func() (int64, error) { return r.deps.Capacity.AvailableBytes(ctx) }}
	if f := r.assets.live.Load(); f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		for digest := range f.pins {
			pins[digest] = true
		}
		for digest := range f.handoffs {
			pins[digest] = true
		}
		if f.validLocked() {
			for _, digest := range f.playing {
				pins[digest] = true
			}
		}
		plan.Priorities = f.priorities
		plan.Managed = f.current != nil && f.current.Manifest.V == 2
	}
	return disk.MaintainCache(plan, purge)
}

func (r *Reconciler) cacheReport(ctx context.Context, disk *localcas.Store) protocol.CacheReport {
	c := &r.assets.control
	p := r.cachePolicy()
	budget := p.MaxBytes
	if c.policy.Load() == nil {
		// Learn the server limit before pruning a cache on boot.
		p.MaxBytes, p.MinFreeBytes = math.MaxInt64, 0
	}
	stats, err := r.cacheInventory(ctx, disk, p, false)
	c.record(err)
	free, err := r.deps.Capacity.AvailableBytes(ctx)
	unknown := err != nil || free < 0
	if unknown {
		free = 0
		c.record(localcas.ErrSpaceUnknown)
	}
	report := protocol.CacheReport{
		UsedBytes: stats.Used, ReservedBytes: stats.Reserved, FreeBytes: free, DiskUnknown: unknown, BudgetBytes: budget,
		BytesFetched: r.assets.fetched.Load(), BytesServed: r.assets.served.Load(),
		ClearedID: c.cleared.ID, ReclaimedBytes: c.cleared.Reclaimed, ProtectedBytes: c.cleared.Protected,
		Files: make([]protocol.CacheEntry, 0, min(protocol.MaxCacheEntries, len(stats.Files))),
	}
	if last := c.lastError.Load(); last != nil {
		report.LastError = *last
	}
	for _, file := range stats.Files {
		if len(report.Files) == protocol.MaxCacheEntries {
			report.Truncated = true
			break
		}
		status := "ready"
		if file.Partial {
			status = "partial"
		} else if file.Pinned {
			status = "pinned"
		}
		report.Files = append(report.Files, protocol.CacheEntry{Digest: file.Digest, Bytes: file.Bytes, State: status})
	}
	return report
}

func (r *Reconciler) syncCache(ctx context.Context) {
	controller, supported := r.deps.Controller.(cacheController)
	disk, ok := r.deps.CAS.(*localcas.Store)
	if !supported || !ok || r.unknownPlayback {
		return
	}
	c := &r.assets.control
	old := c.policy.Load()
	journal, durable := r.deps.Journal.(clearJournal)
	if old == nil && durable {
		last, err := journal.LastCacheClear()
		if err != nil {
			c.record(err)
			return
		}
		c.cleared = last
		if c.limits.Load() == nil {
			limits, err := journal.LastCacheLimits()
			if err != nil {
				c.record(err)
			} else {
				if c.localLimit > 0 {
					limits.MaxBytes = min(limits.MaxBytes, c.localLimit)
				}
				c.limits.Store(&limits)
			}
		}
	}
	syncCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	p, err := controller.SyncCache(syncCtx, r.cacheReport(ctx, disk))
	if err != nil || p.MaxBytes <= 0 || p.MinFreeBytes < 0 || p.BackgroundBytesPerSec < 0 {
		return // A failed first poll leaves automatic writes disabled.
	}
	if c.localLimit > 0 {
		p.MaxBytes = min(p.MaxBytes, c.localLimit)
	}
	if durable {
		limits := state.CacheLimits{MaxBytes: p.MaxBytes, MinFreeBytes: p.MinFreeBytes}
		if saved := c.limits.Load(); saved == nil || *saved != limits {
			if err := journal.RecordCacheLimits(limits); err != nil {
				c.record(err)
			} else {
				c.limits.Store(&limits)
			}
		}
	}
	purge := p.ClearID != "" && p.ClearID != c.cleared.ID
	if !purge && old != nil && *old == p {
		return
	}
	if old == nil {
		c.startAfter = time.Now().Add(rand.N(5 * time.Minute))
	}
	tighter := old != nil && (p.MaxBytes < old.MaxBytes || p.MinFreeBytes > old.MinFreeBytes)
	if purge || tighter {
		if r.placements != nil {
			r.stopPlacements()
			defer r.syncPlacements(r.lkgAssignment, r.lkg)
		}
	}
	if f := r.assets.live.Load(); f != nil && (purge || tighter || !p.Enabled) {
		// Fence new fills before joining writers. Existing local readers stay
		// pinned and a growing response can continue over the network.
		f.mu.Lock()
		f.paused = true
		for _, flight := range f.flights {
			flight.streamOnly = true
		}
		f.mu.Unlock()
		f.stopFlights()
		defer func() {
			f.mu.Lock()
			f.paused = false
			f.mu.Unlock()
		}()
	}
	if purge || tighter || old == nil {
		stats, err := r.cacheInventory(ctx, disk, p, purge)
		if purge && err == nil {
			result := state.CacheClear{ID: p.ClearID, Reclaimed: stats.Reclaimed, Protected: stats.Protected}
			if durable {
				err = journal.RecordCacheClear(result)
			}
			if err == nil {
				c.cleared = result
			}
		}
		if err != nil {
			c.record(err)
			if purge {
				p.Enabled = false // Retry the unacknowledged clear before refilling.
			}
		}
	}
	c.policy.Store(&p)
}
