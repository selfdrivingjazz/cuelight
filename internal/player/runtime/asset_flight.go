package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

// All consumers of one digest share one writer and one upstream request at
// a time. The feed mutex protects the flight table and readable extents.
type assetFlight struct {
	feed           *assetFeed
	asset          appassets.Asset
	ctx            context.Context
	cancel         context.CancelFunc
	admitted       chan struct{}
	deferred       chan struct{}
	done           chan struct{}
	err            error
	changed        chan struct{}
	readers        int
	ranges         []byteSpan
	next           int64
	request        byteSpan
	interrupt      context.CancelFunc
	expiry         *time.Timer
	interruptLease context.CancelFunc
	urgent         bool
	streamOnly     bool
	due            time.Time
	etag           string
	resumeLease    chan struct{}
	leaseID        string
	heldLease      bool
	hashProgress   atomic.Int64
	authorized     bool
}

func (flight *assetFlight) renewLocked() {
	f := flight.feed
	now := f.clock.Now()
	expiry := f.current.Manifest.ExpiresAt
	remaining := min(expiry.Sub(now), expiry.Sub(f.server)-now.Sub(f.received))
	if flight.expiry == nil {
		flight.expiry = time.AfterFunc(remaining, flight.cancel)
	} else {
		flight.expiry.Reset(remaining)
	}
}

// A surviving partial is private until the whole digest verifies. A decoder
// must keep its stream; subsequent joins must not promote or restart the fill.
func (flight *assetFlight) recovering() bool {
	select {
	case <-flight.deferred:
		return true
	default:
		return false
	}
}

func (f *assetFeed) startFlightLocked(a appassets.Asset, urgent bool) *assetFlight {
	if f.flights == nil {
		f.flights = make(map[string]*assetFlight)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	flight := &assetFlight{feed: f, asset: a, ctx: ctx, cancel: cancel, done: make(chan struct{}), admitted: make(chan struct{}), urgent: urgent}
	if f.current.Manifest.V == 2 {
		flight.deferred = make(chan struct{})
	}
	flight.renewLocked()
	f.flights[a.SHA256] = flight
	origin := f.current
	go func() {
		err := f.download(ctx, flight)
		f.mu.Lock()
		defer f.mu.Unlock()
		flight.expiry.Stop()
		if accessDenied(err) && f.current == origin {
			f.withdrawLocked()
		}
		if errors.Is(err, localcas.ErrCacheFull) || errors.Is(err, localcas.ErrSpaceUnknown) || errors.Is(err, syscall.ENOSPC) {
			flight.streamOnly = true
			f.bridge.control.record(err)
		} else if err != nil && ctx.Err() == nil && !errors.Is(err, errLeaseUnavailable) && !errors.Is(err, os.ErrNotExist) {
			f.bridge.control.record(err)
		}
		flight.err = err
		// The writer can stop before the last decoder finishes streaming
		// the suffix. Keep that transport out of the speculative queue.
		if err != nil && flight.streamOnly && flight.etag != "" && flight.readers > 0 {
			if f.fallbacks == nil {
				f.fallbacks = make(map[string]*assetFlight)
			}
			f.fallbacks[a.SHA256] = flight
		}
		delete(f.flights, a.SHA256)
		close(flight.done)
		cancel()
	}()
	return flight
}

func (f *assetFeed) stopFlights() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, flight := range f.flights {
		flight.cancel()
		f.mu.Unlock()
		<-flight.done
		f.mu.Lock()
	}
}

func (flight *assetFlight) signalLocked() {
	if flight.changed != nil {
		close(flight.changed)
		flight.changed = nil
	}
}

// joinPlayback gives a cold reader priority over speculation. Cancel and
// release the old reservation before admission; a later poll resumes it.
func (f *assetFeed) joinPlayback(ctx context.Context, a appassets.Asset) *assetFlight {
	for ctx.Err() == nil {
		f.mu.Lock()
		if f.paused || !f.allowedLocked(a) {
			f.mu.Unlock()
			return nil
		}
		if flight := f.fallbacks[a.SHA256]; flight != nil {
			flight.readers++
			f.mu.Unlock()
			return flight
		}
		flight := f.flights[a.SHA256]
		if flight != nil && flight.recovering() {
			f.mu.Unlock()
			return nil
		}
		var wait chan struct{}
		if flight != nil && flight.ctx.Err() != nil {
			wait = flight.done
		} else if flight == nil {
			p := f.policy()
			if !p.Enabled || !f.retainLocked(a, p.MaxBytes) && f.verified[a.SHA256] == nil {
				f.mu.Unlock()
				return nil
			}
			for _, other := range f.flights {
				if other.readers == 0 {
					other.cancel()
					wait = other.done
					break
				}
			}
			if wait == nil {
				// Allow a picture and audio bed on both sides of a cut.
				if len(f.flights) >= 4 {
					f.mu.Unlock()
					return nil
				}
				flight = f.startFlightLocked(a, true)
			}
		}
		if wait == nil {
			flight.readers++
			if !flight.urgent {
				flight.urgent = true
				if flight.interruptLease != nil {
					flight.interruptLease()
				}
				flight.signalLocked()
			}
			f.mu.Unlock()
			return flight
		}
		f.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

type progressiveReader struct {
	ctx          context.Context
	asset        appassets.Asset
	requestedGap bool
	flight       *assetFlight
	file         *os.File
	release      func()
	fallback     io.ReadCloser
	fallbackAt   int64
}

func (r *progressiveReader) open(f *assetFeed, a appassets.Asset) bool {
	r.asset = a
	r.flight = f.joinPlayback(r.ctx, a)
	if r.flight == nil {
		return false
	}
	select {
	case <-r.flight.admitted:
		return true
	case <-r.flight.deferred:
		return false
	case <-r.flight.done:
		return r.flight.err == nil || r.flight.streamOnly && r.flight.etag != ""
	case <-r.ctx.Done():
		return false
	}
}

func (r *progressiveReader) close() {
	if r.flight == nil {
		return
	}
	if r.release != nil {
		r.release()
	}
	if r.fallback != nil {
		_ = r.fallback.Close()
	}
	flight := r.flight
	f := flight.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	flight.readers--
	if flight.readers == 0 && f.fallbacks[flight.asset.SHA256] == flight {
		delete(f.fallbacks, flight.asset.SHA256)
	}
	if flight.readers == 0 && flight.ctx.Err() == nil && !flight.recovering() && (r.ctx.Err() != nil || f.managed) {
		// Chromium often aborts a response and immediately opens a new
		// range for a seek. Keep the same upstream alive across that gap.
		time.AfterFunc(time.Second, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			if flight.readers != 0 || flight.ctx.Err() != nil || flight.recovering() {
				return
			}
			if !f.managed || !f.allowedContentLocked(flight.asset) || f.byDigest[flight.asset.SHA256].Streaming || !f.retainLocked(flight.asset, f.policy().MaxBytes) {
				flight.cancel()
				return
			}
			// Picture and audio can both become background work after a
			// cut. Keep a single paced writer per node; the next queue pass
			// resumes the lower-ranked prefix.
			for digest, other := range f.flights {
				if other == flight || other.urgent || other.ctx.Err() != nil {
					continue
				}
				if f.priorities[digest] <= f.priorities[flight.asset.SHA256] {
					flight.cancel()
					return
				}
				other.cancel()
			}
			flight.urgent = false
			if flight.resumeLease != nil {
				flight.authorized = false
				select {
				case flight.resumeLease <- struct{}{}:
				default:
				}
			}
		})
	}
}

// Once response headers are out, a 404 is no longer possible. Continue
// exactly at the decoder's next offset, bound to the same upstream ETag.
// Revocation and digest failures never take this path.
func (r *progressiveReader) streamAt(p []byte, off int64) (int, error) {
	if r.release != nil {
		r.release()
		r.release = nil
	}
	if r.fallback != nil && r.fallbackAt != off {
		_ = r.fallback.Close()
		r.fallback = nil
	}
	if r.fallback == nil {
		body, err := r.flight.feed.fetch(r.ctx, r.asset, byteSpan{off, r.asset.Bytes}, r.flight.etag)
		if err != nil {
			return 0, err
		}
		r.fallback, r.fallbackAt = body, off
	}
	n, err := io.ReadFull(r.fallback, p)
	r.fallbackAt += int64(n)
	return n, err
}

// SectionReader supplies ServeContent's signed length and independent seek
// position. ReadAt waits only for the requested bytes, not for an entire file.
func (r *progressiveReader) ReadAt(p []byte, off int64) (int, error) {
	flight := r.flight
	if flight == nil {
		return 0, io.ErrClosedPipe
	}
	f := flight.feed
	for r.ctx.Err() == nil {
		f.mu.Lock()
		if !f.allowedLocked(r.asset) {
			f.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		select {
		case <-flight.done:
			if flight.err != nil {
				stream := flight.streamOnly && flight.etag != ""
				f.mu.Unlock()
				if stream {
					return r.streamAt(p, off)
				}
				return 0, flight.err
			}
			if r.file == nil {
				r.file, r.release, _ = f.openLocked(r.asset)
			}
			f.mu.Unlock()
			if r.file == nil {
				return 0, os.ErrNotExist
			}
			return r.file.ReadAt(p, off)
		default:
		}
		n := flight.readableLocked(off)
		// A backward seek may start in buffered bytes. Spend this range's
		// one priority request only when it first needs missing data, so
		// competing readers cannot repeatedly interrupt one another.
		if n == 0 && !r.requestedGap {
			r.requestedGap = true
			flight.prioritizeLocked(off)
		}
		if n > 0 {
			if r.file == nil {
				var err error
				r.file, r.release, err = f.cache.OpenPartialPinned(flight.asset.SHA256)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					f.mu.Unlock()
					return 0, err
				}
			}
			if r.file != nil {
				f.mu.Unlock()
				return r.file.ReadAt(p[:min(int64(len(p)), n)], off)
			}
			// The writer has already renamed the prefix. Await publication.
		}
		if flight.changed == nil {
			flight.changed = make(chan struct{})
		}
		changed := flight.changed
		f.mu.Unlock()
		select {
		case <-changed:
		case <-flight.done:
		case <-r.ctx.Done():
		}
	}
	return 0, r.ctx.Err()
}
