package runtime

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type assetSource interface {
	Controller
	GetAppAssets(context.Context) (*appassets.Envelope, time.Time, error)
}

type assetJournal interface {
	AcceptAppAssets(appassets.Envelope) error
	WithdrawAppAssets() error
}

type assetBridge struct {
	control                                cacheControl
	live                                   atomic.Pointer[assetFeed]
	hits, misses, served, fetched, fetches atomic.Int64
	last                                   [5]int64
}

// A feed is created only for an authenticated app launch. Its CAS writer
// runs instead of the placement feed, never alongside it or reconciliation.
type assetFeed struct {
	ctx                   context.Context
	cancel                context.CancelFunc
	done                  chan struct{}
	source                assetSource
	leases                prefetchController
	managed               bool
	journal               assetJournal
	cache                 *localcas.Store
	capacity              Capacity
	clock                 Clock
	config                Config
	bridge                *assetBridge
	generation            int64
	digest, origin, token string
	pins                  map[string]bool

	mu               sync.Mutex
	paused           bool
	playing          map[string]string
	handoffs         map[string]int
	priorities       map[string]int
	byID             map[string]appassets.Asset
	byDigest         map[string]appassets.Asset
	queue            []appassets.Asset
	plannedBudget    int64
	retained         map[string]bool
	current          *appassets.Envelope
	server, received time.Time
	verified         map[string]os.FileInfo
	grants           map[string]assetGrant
	flights          map[string]*assetFlight
	fallbacks        map[string]*assetFlight
	wake             chan struct{}
	refresh          chan struct{}
}

func opaqueToken() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (r *Reconciler) startAssets(ctx context.Context, assignment client.Assignment, c renderer.Candidate) *renderer.AppAssetBridge {
	if c.Kind != release.PresentationWeb || !c.AppAccess || assignment.NodeID != r.config.NodeID {
		return nil
	}
	origin, err := appassets.Origin(c.WebURL)
	source, ok := r.deps.Controller.(assetSource)
	cache, disk := r.deps.CAS.(*localcas.Store)
	journal, durable := r.deps.Journal.(assetJournal)
	if err != nil || !ok || !disk || !durable || !isLoopbackURL(r.config.AppAssetsURL) {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	f := &assetFeed{
		ctx: ctx, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1), source: source, journal: journal,
		cache: cache, capacity: r.deps.Capacity, clock: r.deps.Clock, config: r.config, bridge: &r.assets,
		generation: assignment.DesiredGeneration, digest: c.ReleaseDigest, origin: origin, token: opaqueToken(),
		pins: make(map[string]bool), verified: make(map[string]os.FileInfo), grants: make(map[string]assetGrant),
	}
	f.leases, _ = source.(prefetchController)
	_, f.managed = source.(cacheController)
	// Until probation commits, the old renderer may still need every one
	// of its files, including future schedule items and active overlays.
	pinCandidate(f.pins, r.lkg)
	for digest, expiry := range r.placementMedia {
		if expiry.After(f.clock.Now()) {
			f.pins[digest] = true
		}
	}
	r.assets.live.Store(f)
	go f.run()
	return &renderer.AppAssetBridge{BaseURL: r.config.AppAssetsURL, Token: f.token, Join: true, Managed: true}
}

func (r *Reconciler) stopAssets() {
	if f := r.assets.live.Swap(nil); f != nil {
		f.cancel()
		<-f.done
		r.lkg.LaunchAssets = nil
	}
}

func accessDenied(err error) bool {
	var status *client.StatusError
	return errors.As(err, &status) && (status.StatusCode == http.StatusForbidden || status.StatusCode == http.StatusUnauthorized)
}

// The mTLS response Date establishes trusted time anew on every valid poll.
// Advance it using elapsed monotonic time. Reject a bad RTC, clock steps and
// suspend gaps instead of extending the window by rolling wall time back.
func (f *assetFeed) validLocked() bool {
	if f.current == nil || f.ctx.Err() != nil {
		return false
	}
	now := f.clock.Now()
	elapsed := now.Sub(f.received)
	trusted := f.server.Add(elapsed)
	expires := f.current.Manifest.ExpiresAt
	return elapsed >= 0 && client.ClockTrusted(now, trusted) && trusted.Before(expires) && now.Before(expires)
}

func (f *assetFeed) accept(e *appassets.Envelope, server time.Time) bool {
	now := f.clock.Now()
	m := e.Manifest
	if m.Node != f.config.NodeID || m.CredentialEpoch != f.config.EventEpoch || m.Generation != f.generation || m.ReleaseDigest != f.digest || m.AppOrigin != f.origin ||
		!client.ClockTrusted(now, server) || !now.Before(m.ExpiresAt) || appassets.Verify(*e, f.config.PublisherKeyID, f.config.PublisherPublicKey, server) != nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.current != nil && f.current.Signature == e.Signature {
		if !f.validLocked() && server.After(f.server) {
			// A fresh authenticated response can restore time after suspend.
			f.received, f.server = now, server
		}
		return f.validLocked()
	}
	if f.ctx.Err() != nil || f.journal.AcceptAppAssets(*e) != nil {
		return false
	}
	f.current, f.server, f.received = e, server, now
	f.indexLocked(m)
	for kind, digest := range f.playing {
		if _, ok := f.byDigest[digest]; !ok || m.V != 2 {
			delete(f.playing, kind)
		}
	}
	for _, a := range m.Assets {
		if a.Streaming {
			delete(f.playing, playbackKind(a))
		}
	}
	for _, flight := range f.flights {
		blocked := f.byDigest[flight.asset.SHA256].Streaming && !flight.recovering()
		if !f.allowedContentLocked(flight.asset) || !flight.urgent && (blocked || !f.retainLocked(flight.asset, f.policy().MaxBytes)) {
			flight.cancel()
		} else {
			flight.renewLocked()
		}
		flight.signalLocked()
	}
	for path, g := range f.grants {
		if !f.allowedLocked(g.asset) || g.managed != (m.V == 2) {
			delete(f.grants, path)
		}
	}
	return true
}

// Immutable for the life of a signed revision. Rank, not playback order,
// controls retention. Aliases share one entry and one transfer.
func (f *assetFeed) indexLocked(m appassets.Manifest) {
	f.plannedBudget = 0
	f.byID = make(map[string]appassets.Asset, len(m.Assets))
	f.byDigest = make(map[string]appassets.Asset, len(m.Assets))
	queue := slices.Clone(m.Assets)
	slices.SortStableFunc(queue, func(a, b appassets.Asset) int {
		if m.V == 2 && a.Priority == b.Priority {
			return cmp.Compare(a.SHA256, b.SHA256)
		}
		return cmp.Compare(a.Priority, b.Priority)
	})
	f.priorities = make(map[string]int, len(queue))
	f.queue = queue[:0]
	for _, a := range queue {
		f.byID[a.ID] = a
		if alias, ok := f.byDigest[a.SHA256]; ok {
			if a.Streaming {
				alias.Streaming = true
				f.byDigest[a.SHA256] = alias
			}
			continue
		}
		f.byDigest[a.SHA256] = a
		rank := a.Priority
		if m.V == 2 {
			rank = len(f.queue)
		}
		f.priorities[a.SHA256] = rank
		f.queue = append(f.queue, a)
	}
}

func (f *assetFeed) withdraw() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.withdrawLocked()
}

func (f *assetFeed) withdrawLocked() {
	f.current = nil
	f.byID, f.byDigest, f.priorities, f.queue = nil, nil, nil, nil
	for _, flight := range f.flights {
		flight.cancel()
	}
	clear(f.grants)
	clear(f.playing)
	clear(f.verified)
	_ = f.journal.WithdrawAppAssets()
}

// A nomination can arrive between periodic polls. Coalesce playback misses
// into a fresh authenticated poll, never a page-supplied URL or manifest.
func (f *assetFeed) refreshForPlay(ctx context.Context) {
	if f.wake == nil {
		return
	}
	f.mu.Lock()
	if f.refresh == nil {
		f.refresh = make(chan struct{})
		f.wake <- struct{}{}
	}
	done := f.refresh
	f.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-f.ctx.Done():
	case <-done:
	}
}

// Spacing, not a debounce: a continuous burst cannot defer authorization
// indefinitely or cause more than seven polls in any one-second window.
const assetRefreshSpacing = 150 * time.Millisecond

// Poll independently of downloads so withdrawal and priority changes take
// effect even during a long transfer. Only this goroutine polls control.
func (f *assetFeed) run() {
	defer close(f.done)
	defer f.stopFlights()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	var cancel context.CancelFunc
	var done chan struct{}
	stop := func() {
		if done != nil {
			cancel()
			<-done
			done = nil
		}
	}
	defer stop()
	var signature string
	var nextRefresh time.Time
	withdrawn := false
	for f.ctx.Err() == nil {
		if delay := time.Until(nextRefresh); delay > 0 {
			select {
			case <-f.ctx.Done():
				return
			case <-time.After(delay):
			}
		}
		// One fresh response covers all requests queued before the poll.
		// A nomination that arrives during I/O needs the next response.
		f.mu.Lock()
		notify := f.refresh
		f.refresh = nil
		select {
		case <-f.wake:
		default:
		}
		f.mu.Unlock()
		nextRefresh = time.Now().Add(assetRefreshSpacing)
		e, server, err := f.source.GetAppAssets(f.ctx)
		if accessDenied(err) || err == nil && e == nil {
			if !withdrawn {
				f.withdraw()
				withdrawn = true
			}
			stop()
		} else if err == nil && f.accept(e, server) {
			withdrawn = false
			if done == nil || signature != e.Signature {
				stop()
				signature = e.Signature
				ctx, cancelPrefetch := context.WithCancel(f.ctx)
				cancel = cancelPrefetch
				done = make(chan struct{})
				go func() {
					defer close(done)
					defer cancelPrefetch()
					_ = f.prefetch(ctx, e.Manifest)
				}()
			}
		}
		if notify != nil {
			close(notify)
		}
	wait:
		for {
			select {
			case <-f.ctx.Done():
				return
			case <-done:
				done = nil
			case <-ticker.C:
				break wait
			case <-f.wake:
				break wait
			}
		}
	}
}

// Process-lifetime totals, reported once per changed heartbeat rather than
// per range. Playback status is independent of speculative availability.
func (r *Reconciler) reportAssets() {
	b := &r.assets
	totals := [5]int64{b.hits.Load(), b.misses.Load(), b.served.Load(), b.fetched.Load(), b.fetches.Load()}
	if totals != b.last {
		b.last = totals
		r.event("app_assets_cache", r.snapshot.ObservedGeneration, map[string]any{
			"hits": totals[0], "misses": totals[1], "bytesServed": totals[2], "bytesFetched": totals[3], "fetches": totals[4],
		})
	}
}
