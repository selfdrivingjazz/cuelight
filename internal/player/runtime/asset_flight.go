package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
)

// A progressive response is a stream, not a cache hit. All consumers of one
// digest share a single writer; no per-reader byte buffers or second GETs.
// The feed mutex protects the flight table and the growing readable prefix.
type assetFlight struct {
	feed      *assetFeed
	asset     appassets.Asset
	ctx       context.Context
	cancel    context.CancelFunc
	admitted  chan struct{}
	done      chan struct{}
	err       error
	changed   chan struct{}
	available int64
	readers   int
}

func (f *assetFeed) startFlightLocked(a appassets.Asset, priorities map[string]int) *assetFlight {
	if f.flights == nil {
		f.flights = make(map[string]*assetFlight)
	}
	now := f.clock.Now()
	expiry := f.current.Manifest.ExpiresAt
	remaining := min(expiry.Sub(now), expiry.Sub(f.server)-now.Sub(f.received))
	ctx, cancel := context.WithTimeout(f.ctx, remaining)
	flight := &assetFlight{feed: f, asset: a, ctx: ctx, cancel: cancel, done: make(chan struct{}), admitted: make(chan struct{})}
	f.flights[a.SHA256] = flight
	go func() {
		err := f.download(ctx, flight, priorities)
		if accessDenied(err) {
			f.withdraw()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		flight.err = err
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

func (flight *assetFlight) progress(n int64) {
	f := flight.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if n == 0 {
		close(flight.admitted)
		return
	}
	// Even the last byte of a full-body response waits for verification.
	flight.available = min(n, flight.asset.Bytes-1)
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
		if !f.allowedLocked(a) {
			f.mu.Unlock()
			return nil
		}
		flight := f.flights[a.SHA256]
		var wait chan struct{}
		if flight != nil && flight.ctx.Err() != nil {
			wait = flight.done
		} else if flight == nil {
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
				flight = f.startFlightLocked(a, nil)
			}
		}
		if wait == nil {
			flight.readers++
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
	ctx     context.Context
	flight  *assetFlight
	file    *os.File
	release func()
}

func (r *progressiveReader) open(f *assetFeed, a appassets.Asset) bool {
	r.flight = f.joinPlayback(r.ctx, a)
	if r.flight == nil {
		return false
	}
	select {
	case <-r.flight.admitted:
		return true
	case <-r.flight.done:
		return r.flight.err == nil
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
	flight := r.flight
	f := flight.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	flight.readers--
	if flight.readers == 0 && flight.ctx.Err() == nil && r.ctx.Err() != nil {
		// Chromium often aborts a response and immediately opens a new
		// range for a seek. Keep the same upstream alive across that gap.
		time.AfterFunc(time.Second, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			if flight.readers == 0 {
				flight.cancel()
			}
		})
	}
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
		if !f.allowedLocked(flight.asset) {
			f.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		select {
		case <-flight.done:
			if flight.err != nil {
				f.mu.Unlock()
				return 0, flight.err
			}
			if r.file == nil {
				r.file, r.release, _ = f.openLocked(flight.asset)
			}
			f.mu.Unlock()
			if r.file == nil {
				return 0, os.ErrNotExist
			}
			return r.file.ReadAt(p, off)
		default:
		}
		if n := flight.available - off; n > 0 {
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
