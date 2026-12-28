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
	"syscall"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

// Leave headroom for the journal, the desktop profile and required writes.
const prefetchReserve = 64 << 20

func (f *assetFeed) policy() protocol.CachePolicy {
	if p := f.bridge.control.policy.Load(); p != nil {
		return *p
	}
	return protocol.CachePolicy{Enabled: !f.managed, MaxBytes: f.config.CacheMaxBytes, MinFreeBytes: prefetchReserve}
}

// Plan a stable fitting subset before the first request, including when
// playback opens the last file first. A large miss doesn't block smaller
// later files. Actual admission still checks current disk space and pins.
func (f *assetFeed) retainLocked(a appassets.Asset, budget int64) bool {
	if f.current.Manifest.V != 2 {
		return true
	}
	if f.plannedBudget != budget {
		f.plannedBudget = budget
		f.retained = make(map[string]bool)
		for _, file := range f.queue {
			if file.Bytes <= budget {
				f.retained[file.SHA256] = true
				budget -= file.Bytes
			}
		}
	}
	return f.retained[a.SHA256]
}

func (f *assetFeed) prefetch(ctx context.Context, m appassets.Manifest) error {
	f.mu.Lock()
	queue := f.queue
	f.mu.Unlock()
	for _, a := range queue {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f.mu.Lock()
		if f.paused || !f.allowedLocked(a) || f.current.Manifest.Revision != m.Revision {
			f.mu.Unlock()
			return context.Canceled
		}
		if f.fallbacks[a.SHA256] != nil {
			f.mu.Unlock()
			continue
		}
		flight := f.flights[a.SHA256]
		if flight == nil && m.V == 2 {
			p := f.policy()
			known := f.verified[a.SHA256]
			skip := !p.Enabled || f.byDigest[a.SHA256].Streaming || time.Now().Before(f.bridge.control.startAfter) || !f.retainLocked(a, p.MaxBytes)
			if known != nil || skip {
				// Handle eviction, corruption and an explicit clear. Verification
				// of existing files must work during jitter and while saving is off.
				f.mu.Unlock()
				info, err := f.cache.FileInfo(a.SHA256)
				if err != nil && skip {
					continue
				}
				if err == nil && sameObject(known, info) {
					continue
				}
				f.mu.Lock()
				if f.paused || !f.allowedLocked(a) || f.current.Manifest.Revision != m.Revision {
					f.mu.Unlock()
					return context.Canceled
				}
				if f.fallbacks[a.SHA256] != nil {
					f.mu.Unlock()
					continue
				}
				flight = f.flights[a.SHA256]
			}
		}
		if flight == nil {
			// The next poll resumes the speculative queue. Do not contend
			// with a different in-flight picture or audio stream.
			if len(f.flights) > 0 {
				f.mu.Unlock()
				return nil
			}
			flight = f.startFlightLocked(a, false)
		}
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			// A renewed signature replaces the queue, not the underlying
			// flight. accept cancels obsolete work on lineup changes.
			return ctx.Err()
		case <-flight.done:
			if accessDenied(flight.err) || errors.Is(flight.err, context.Canceled) {
				return flight.err
			}
			if errors.Is(flight.err, errLeaseUnavailable) || errors.Is(flight.err, localcas.ErrSpaceUnknown) || errors.Is(flight.err, syscall.ENOSPC) {
				return nil
			}
		}
	}
	return nil
}

func (f *assetFeed) download(ctx context.Context, flight *assetFlight) error {
	a := flight.asset
	if err := f.checkCached(ctx, a); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f.mu.Lock()
	p := f.policy()
	if ctx.Err() != nil || f.paused || !f.allowedContentLocked(a) {
		f.mu.Unlock()
		return context.Canceled
	}
	managed := f.current.Manifest.V == 2
	limit := p.MaxBytes
	if !managed {
		limit = min(int64(appassets.MaxPrefetchBytes), limit/4)
	}
	if a.Bytes > limit || !f.retainLocked(a, limit) {
		f.mu.Unlock()
		return localcas.ErrCacheFull
	}
	if !p.Enabled || managed && !flight.urgent && (f.byDigest[a.SHA256].Streaming || time.Now().Before(f.bridge.control.startAfter)) {
		f.mu.Unlock()
		return os.ErrNotExist
	}
	f.mu.Unlock()
	plan := localcas.CachePlan{
		MaxBytes: p.MaxBytes, Required: a.Bytes, MinFreeBytes: p.MinFreeBytes, Managed: managed,
		AvailableNow: func() (int64, error) { return f.capacity.AvailableBytes(ctx) },
		PartialGrace: f.config.PartialGrace,
		Prefetch:     a.SHA256, PrefetchLimit: limit,
	}
	// A denied lease should neither evict warm objects nor create and
	// unlink an empty prefix at every poll.
	if f.leases != nil {
		plan.DiskHeadroom = localcas.WriteHeadroom
		plan.Progress = func(n int64) { flight.hashProgress.Add(n) }
		free, err := plan.AvailableNow()
		if err != nil || free < 0 {
			return localcas.ErrSpaceUnknown
		}
		if free < p.MinFreeBytes {
			return localcas.ErrCacheFull
		}
		f.mu.Lock()
		flight.resumeLease = make(chan struct{}, 1)
		f.mu.Unlock()
		if !flight.acquire(ctx) {
			return errLeaseUnavailable
		}
		defer flight.releaseLease()
	}
	// A lease can take seconds. Snapshot pins and admit while holding
	// the same lock as the decoder's range-to-range playback pin.
	f.mu.Lock()
	if ctx.Err() != nil || f.paused || !f.allowedContentLocked(a) || !f.policy().Enabled ||
		!f.retainLocked(a, limit) || managed && !flight.urgent && f.byDigest[a.SHA256].Streaming {
		f.mu.Unlock()
		return context.Canceled
	}
	plan.Now, plan.Pinned, plan.Priorities = f.clock.Now(), f.pinsLocked(), f.priorities
	if !managed && flight.urgent {
		plan.Priorities = maps.Clone(f.priorities)
		plan.Priorities[a.SHA256] = -1
	}
	reservation, err := f.cache.Reserve(plan)
	if err == nil && managed && reservation.Recovered() {
		// Return a miss immediately. Recovered extents are not safe to
		// serve progressively, and a whole-file hash can take minutes.
		flight.urgent = false
		close(flight.deferred)
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if f.leases != nil {
		if flight.recovering() && !flight.heldLease && !flight.acquire(ctx) {
			reservation.Release()
			return errLeaseUnavailable
		}
		leaseCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go flight.renewLease(leaseCtx, done)
		defer func() {
			cancel()
			<-done
		}()
	}
	obj, err := reservation.Resume(ctx, flight.admitted, flight.fill)
	if err != nil {
		return err
	}
	info, err := os.Stat(obj.Path)
	if err != nil {
		return err
	}
	if info.Size() != a.Bytes {
		return ErrReleaseBinding
	}
	f.remember(ctx, a.SHA256, info)
	f.bridge.control.lastError.Store(nil)
	return nil
}

func (f *assetFeed) remember(ctx context.Context, digest string, info os.FileInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() != nil || !f.validLocked() || f.byDigest[digest].SHA256 == "" {
		return
	}
	// File identity is not authority. Reuse verification across scope
	// changes so returning to a large file does not rehash it before play.
	// Lookup still requires a current signed entry and an unchanged file.
	if len(f.verified) >= appassets.MaxManagedAssets && f.verified[digest] == nil {
		for old := range f.verified {
			if f.byDigest[old].SHA256 == "" {
				delete(f.verified, old)
				break
			}
		}
	}
	f.verified[digest] = info
}

func sameObject(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Mode().IsRegular() && b.Mode().IsRegular() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

// Verify disk hits once per process/file identity, not on every range. Do
// not expose the path during hashing, or accept a post-verification rewrite.
func (f *assetFeed) checkCached(ctx context.Context, a appassets.Asset) error {
	file, err := f.cache.Open(a.SHA256)
	if err != nil {
		return err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return ErrReleaseBinding
	}
	f.mu.Lock()
	known := sameObject(before, f.verified[a.SHA256]) && before.Size() == a.Bytes
	if !known {
		delete(f.verified, a.SHA256)
	}
	f.mu.Unlock()
	if known {
		return nil
	}
	if before.Size() != a.Bytes {
		return f.discard(a.SHA256, before)
	}
	h := sha256.New()
	if _, err := io.Copy(h, cancellableReader{ctx, file}); err != nil {
		return err
	}
	after, err := file.Stat()
	if err != nil || !sameObject(before, after) {
		return ErrReleaseBinding
	}
	if hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return f.discard(a.SHA256, after)
	}
	f.remember(ctx, a.SHA256, after)
	return nil
}

func (f *assetFeed) pinsLocked() map[string]bool {
	if len(f.playing) == 0 && len(f.handoffs) == 0 {
		return f.pins
	}
	pins := make(map[string]bool, len(f.pins)+len(f.playing)+len(f.handoffs))
	maps.Copy(pins, f.pins)
	for digest := range f.handoffs {
		pins[digest] = true
	}
	for _, digest := range f.playing {
		pins[digest] = true
	}
	return pins
}

func (f *assetFeed) discard(digest string, observed os.FileInfo) error {
	f.mu.Lock()
	pins := f.pinsLocked()
	f.mu.Unlock()
	if err := f.cache.DiscardCorrupt(digest, observed, pins); err != nil {
		return err
	}
	// Re-enter normal admission, including pressure and priority checks.
	return os.ErrNotExist
}

type cancellableReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (f *assetFeed) fetch(ctx context.Context, a appassets.Asset, span byteSpan, etag string) (io.ReadCloser, error) {
	var requested *client.ByteRange
	if span.start != 0 || span.end != a.Bytes {
		requested = &client.ByteRange{Start: span.start}
		if span.end != a.Bytes {
			last := span.end - 1
			requested.End = &last
		}
	}
	body, err := f.source.GetArtifact(ctx, a.SHA256, requested, etag)
	if err != nil {
		return nil, err
	}
	if body.Partial != (requested != nil) || body.Size != span.end-span.start || body.ETag != etag ||
		requested != nil && body.ContentRange != fmt.Sprintf("bytes %d-%d/%d", span.start, span.end-1, a.Bytes) {
		_ = body.Body.Close()
		return nil, ErrReleaseBinding
	}
	f.bridge.fetches.Add(1)
	return &downloadCounter{body.Body, f.bridge}, nil
}

type downloadCounter struct {
	io.ReadCloser
	bridge *assetBridge
}

func (c *downloadCounter) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.bridge.fetched.Add(int64(n))
	return n, err
}
