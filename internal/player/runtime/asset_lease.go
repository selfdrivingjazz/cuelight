package runtime

import (
	"context"
	"errors"
	"time"
)

type prefetchController interface {
	AcquirePrefetch(context.Context) (bool, error)
}

var errLeaseUnavailable = errors.New("background download lease unavailable")

// One speculative writer per node. A foreground reader bypasses both the
// lease and the cap, even when it joins an already throttled transfer.
func (flight *assetFlight) acquire(ctx context.Context) bool {
	f := flight.feed
	f.mu.Lock()
	if f.leases == nil || flight.urgent {
		f.mu.Unlock()
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	flight.interruptLease = cancel
	f.mu.Unlock()
	ok, err := f.leases.AcquirePrefetch(ctx)
	cancel()
	f.mu.Lock()
	defer f.mu.Unlock()
	flight.interruptLease = nil
	if ok && err == nil {
		flight.authorized = true
		flight.signalLocked()
	}
	return flight.urgent || ok && err == nil
}

func (flight *assetFlight) renewLease(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-flight.resumeLease:
		}
		if !flight.acquire(ctx) {
			flight.feed.mu.Lock()
			if !flight.urgent && ctx.Err() == nil {
				flight.cancel()
			}
			flight.feed.mu.Unlock()
		}
	}
}

func (flight *assetFlight) pace(n int) error {
	f := flight.feed
	if f.leases != nil {
		f.mu.Lock()
		for !flight.urgent && !flight.authorized {
			if flight.changed == nil {
				flight.changed = make(chan struct{})
			}
			wake := flight.changed
			f.mu.Unlock()
			select {
			case <-flight.ctx.Done():
				return flight.ctx.Err()
			case <-wake:
			}
			f.mu.Lock()
		}
		f.mu.Unlock()
	}
	rate := f.policy().BackgroundBytesPerSec
	if rate == 0 {
		return nil
	}
	f.mu.Lock()
	if flight.urgent {
		flight.due = time.Time{}
		f.mu.Unlock()
		return nil
	}
	if flight.changed == nil {
		flight.changed = make(chan struct{})
	}
	wake := flight.changed
	f.mu.Unlock()
	cost := time.Duration(int64(n) * int64(time.Second) / rate)
	// Do not bank unused bandwidth across a slow response or a long seek.
	if flight.due.IsZero() || time.Since(flight.due) > cost {
		flight.due = time.Now()
	}
	flight.due = flight.due.Add(cost)
	for time.Until(flight.due) > 0 {
		select {
		case <-flight.ctx.Done():
			return flight.ctx.Err()
		case <-time.After(time.Until(flight.due)):
			return nil
		case <-wake:
			f.mu.Lock()
			if flight.urgent {
				f.mu.Unlock()
				return nil
			}
			if flight.changed == nil {
				flight.changed = make(chan struct{})
			}
			wake = flight.changed
			f.mu.Unlock()
		}
	}
	return nil
}
