package runtime

import (
	"context"
	"errors"
	"time"
)

type prefetchController interface {
	AcquirePrefetch(context.Context, string) (bool, error)
	ReleasePrefetch(context.Context, string) error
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
	if flight.leaseID == "" {
		flight.leaseID = opaqueToken()
	}
	ok, err := f.leases.AcquirePrefetch(ctx, flight.leaseID)
	cancel()
	f.mu.Lock()
	defer f.mu.Unlock()
	flight.interruptLease = nil
	if ok && err == nil {
		flight.authorized = true
		flight.heldLease = true
		flight.signalLocked()
	}
	return flight.urgent || ok && err == nil
}

// Called by the lease goroutine, or the owner after joining it. Never wait
// under the feed lock. An unreachable controller expires the slot itself.
func (flight *assetFlight) releaseLease() {
	if !flight.heldLease {
		return
	}
	flight.heldLease = false
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = flight.feed.leases.ReleasePrefetch(ctx, flight.leaseID)
}

func (flight *assetFlight) renewLease(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	defer flight.releaseLease()
	var prior int64
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f := flight.feed
			f.mu.Lock()
			urgent := flight.urgent
			// A slow card may spend a full lease rechecking a prefix.
			// Count actual reads too, and respect intentional pacing.
			progress := flight.hashProgress.Load()
			for _, span := range flight.ranges {
				progress += span.end - span.start
			}
			stalled := !urgent && flight.authorized && prior == progress && !time.Now().Before(flight.due)
			prior = progress
			if stalled {
				flight.cancel()
			}
			f.mu.Unlock()
			if stalled {
				return
			}
			if urgent {
				flight.releaseLease()
				continue
			}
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
	cost := time.Duration(int64(n) * int64(time.Second) / rate)
	// Do not bank unused bandwidth across a slow response or a long seek.
	if flight.due.IsZero() || time.Since(flight.due) > cost {
		flight.due = time.Now()
	}
	flight.due = flight.due.Add(cost)
	f.mu.Unlock()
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
