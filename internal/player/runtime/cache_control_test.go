package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
	"github.com/selfdrivingjazz/cuelight/internal/player/state"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type managedSource struct {
	*assetController
	policy    protocol.CachePolicy
	report    protocol.CacheReport
	err       error
	leases    int
	onAcquire func()
	releases  int
	deny      atomic.Bool
}

func (s *managedSource) SyncCache(_ context.Context, report protocol.CacheReport) (protocol.CachePolicy, error) {
	s.report = report
	return s.policy, s.err
}

func (s *managedSource) ReleasePrefetch(context.Context, string) error {
	s.releases++
	return nil
}

func (s *managedSource) AcquirePrefetch(context.Context, string) (bool, error) {
	s.leases++
	if s.onAcquire != nil {
		s.onAcquire()
	}
	return !s.deny.Load(), nil
}

func managedHarness(t *testing.T, limit int64) (*harness, *managedSource, *assetFeed, appassets.Manifest) {
	t.Helper()
	h, ctrl, f, m := assetHarness(t, 64)
	c := &managedSource{assetController: ctrl, policy: protocol.CachePolicy{Enabled: true, MaxBytes: limit}}
	f.managed, f.leases, f.source = true, c, c
	h.runtime.deps.Controller = c
	m.V = 2
	activateAssets(t, h, f, m)
	return h, c, f, m
}

func TestManagedCacheRotationStableAcrossPlaybackRenewalsAndRestart(t *testing.T) {
	h, c, f, m := managedHarness(t, 7)
	first, large, last := m.Assets[0], testAsset(2, "large", 1), testAsset(3, "end", 2)
	c.artifacts[large.SHA256], c.artifacts[last.SHA256] = []byte("large"), []byte("end")
	m.Revision++
	m.Assets = []appassets.Asset{large, last, first}
	activateAssets(t, h, f, m)
	h.runtime.syncCache(t.Context())
	f.bridge.control.startAfter = time.Time{}
	for range 3 {
		if err := f.prefetch(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if f.grant(large.ID, large.SHA256, true) != "" {
			t.Fatal("offered a local decoder switch for an overflow file")
		}
		path := f.resolve(first.ID, first.SHA256)
		h.clock.now = h.clock.now.Add(6 * time.Minute)
		m.IssuedAt = h.clock.now.UTC()
		m.Revision++
		m.Assets = []appassets.Asset{last, first, large}
		activateAssets(t, h, f, m)
		if w := bridgeRequest(f.bridge, f.token, "GET", path, "", ""); w.Body.String() != "abcd" {
			t.Fatalf("loop handle lost after renewal: %d", w.Code)
		}
	}
	clear(f.verified)
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.gets, []string{"abcd", "end"}) || f.resolve(last.ID, last.SHA256) == "" {
		t.Fatalf("rotation churned: %v", c.gets)
	}
	h.runtime.syncCache(t.Context())
	if c.report.UsedBytes != 7 || c.report.ReservedBytes != 0 || c.report.BytesFetched != 7 || c.report.BytesServed != 12 || len(c.report.Files) != 2 {
		t.Fatalf("report: %+v", c.report)
	}
}

func TestManagedCacheFirstSyncFloorUnknownSpaceAndOff(t *testing.T) {
	h, c, f, m := managedHarness(t, 1<<30)
	c.policy.MinFreeBytes = 2 << 30
	c.err = errors.New("offline")
	a := m.Assets[0]
	attempt := func() {
		t.Helper()
		h.runtime.syncCache(t.Context())
		f.bridge.control.startAfter = time.Time{}
		_ = f.prefetch(t.Context(), m)
		if f.grant(a.ID, a.SHA256, true) != "" {
			t.Fatal("offered a cold decoder switch without disk space or policy")
		}
		if len(c.gets) != 0 || c.leases != 0 {
			t.Fatalf("unsafe fill: %v, leases %d", c.gets, c.leases)
		}
	}
	attempt()
	c.err = nil
	// Small gallery card: only 1.67 GB free out of 13.8 GB.
	h.capacity.free = 1_670_000_000
	attempt()
	if c.report.DiskUnknown || c.report.FreeBytes != h.capacity.free || c.report.ReservedBytes != 0 || c.report.UsedBytes != 0 {
		t.Fatalf("below disk floor: %+v", c.report)
	}
	h.capacity.err = syscall.EIO
	attempt()
	if c.report.LastError == "" || !c.report.DiskUnknown || c.report.FreeBytes != 0 {
		t.Fatalf("unknown space: %+v", c.report)
	}
	h.capacity.free, h.capacity.err = 4<<30, nil
	c.policy.Enabled = false
	attempt()
}

func TestManagedCacheClearSurvivesDisconnectAndProtectsPlayback(t *testing.T) {
	h, c, f, m := managedHarness(t, 64)
	r := h.runtime
	r.syncCache(t.Context())
	f.bridge.control.startAfter = time.Time{}
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	obj, err := f.cache.Stat(m.Assets[0].SHA256)
	if err != nil {
		t.Fatal(err)
	}
	r.lkg = renderer.Candidate{Source: obj.Path}
	put := func(data string) localcas.Object {
		t.Helper()
		o, err := f.cache.Put(strings.NewReader(data), "")
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	old, overlay := put("old"), put("overlay")
	r.rememberPlacements([]renderer.Placement{{Content: release.CompositionContent{ArtifactDigest: overlay.Digest}, ExpiresAt: h.clock.now.Add(time.Hour)}})
	c.policy.ClearID = "11111111-2222-3333-4444-555555555555"
	c.err = errors.New("offline")
	r.syncCache(t.Context())
	if _, err := f.cache.Stat(old.Digest); err != nil {
		t.Fatal("cleared while offline")
	}
	c.err = nil
	r.syncCache(t.Context())
	if _, err := f.cache.Stat(old.Digest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale survived: %v", err)
	}
	fresh := put("fresh")
	// Simulate a reboot before the controller has seen the acknowledgement.
	r.assets.control.policy.Store(nil)
	r.assets.control.cleared = state.CacheClear{}
	r.syncCache(t.Context())
	if c.report.ClearedID != c.policy.ClearID || c.report.ReclaimedBytes != 3 || c.report.ProtectedBytes != 11 {
		t.Fatalf("ack: %+v", c.report)
	}
	if _, err := f.cache.Stat(fresh.Digest); err != nil {
		t.Fatal("replayed clear on newly downloaded file")
	}
	c.policy.MaxBytes = 4
	r.syncCache(t.Context())
	for _, o := range []localcas.Object{obj, overlay} {
		if _, err := f.cache.Stat(o.Digest); err != nil {
			t.Fatalf("pinned file lost: %v", err)
		}
	}
	h.clock.now = h.clock.now.Add(time.Hour)
	r.syncCache(t.Context())
	if c.report.UsedBytes != 4 || len(c.report.Files) != 1 || c.report.Files[0].State != "pinned" {
		t.Fatalf("trim: %+v", c.report)
	}
}

func TestManagedCacheFailedFirstSyncHonorsPersistedLimits(t *testing.T) {
	h, c, _, _ := managedHarness(t, 16)
	r := h.runtime
	c.policy.MinFreeBytes = 3 << 30
	r.syncCache(t.Context())
	r.assets.control.limits.Store(nil)
	r.assets.control.policy.Store(nil)
	c.err = errors.New("network unavailable")
	h.capacity.free = 5 << 29
	r.syncCache(t.Context())
	if p := r.cachePolicy(); p.Enabled || p.MaxBytes != 16 || p.MinFreeBytes != 3<<30 {
		t.Fatalf("forgot last disk policy or enabled optional writes: %+v", p)
	}
	if _, err := r.prepareCache(t.Context(), nil, nil, 4); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("required write allowed below saved floor: %v", err)
	}
}

func TestManagedCacheRefusesColdSwitchAndReturnsLease(t *testing.T) {
	h, c, f, m := managedHarness(t, 1<<30)
	c.policy.MinFreeBytes = 2 << 30
	h.capacity.free = c.policy.MinFreeBytes + 50<<20
	h.runtime.syncCache(t.Context())
	f.bridge.control.startAfter = time.Time{}
	m.Assets[0].Bytes = 226_085_798
	m.Revision++
	activateAssets(t, h, f, m)
	a := m.Assets[0]
	w := bridgeRequest(f.bridge, f.token, "POST", "/play", fmt.Sprintf(`{"id":%q,"sha256":%q}`, a.ID, a.SHA256), "")
	if w.Code != 404 {
		t.Fatalf("offered an uncacheable stream switch: %d", w.Code)
	}
	_ = f.prefetch(t.Context(), m)
	if c.leases != 1 || c.releases != 1 || len(c.gets) != 0 {
		t.Fatalf("failed admission: leases %d releases %d gets %v", c.leases, c.releases, c.gets)
	}
}

func TestManagedCacheLeaseRefreshesPlaybackPins(t *testing.T) {
	h, c, f, m := managedHarness(t, 4)
	h.runtime.syncCache(t.Context())
	f.bridge.control.startAfter = time.Time{}
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	prev := m.Assets[0]
	prev.Priority = 1
	next := testAsset(2, "next", 0)
	c.artifacts[next.SHA256] = []byte("next")
	m.Revision++
	m.Assets = []appassets.Asset{next, prev}
	activateAssets(t, h, f, m)
	path := f.resolve(prev.ID, prev.SHA256)
	var prefix string
	c.onAcquire = func() {
		prefix = bridgeRequest(f.bridge, f.token, "GET", path, "", "bytes=0-1").Body.String()
	}
	_ = f.prefetch(t.Context(), m)
	suffix := bridgeRequest(f.bridge, f.token, "GET", path, "", "bytes=2-").Body.String()
	if prefix+suffix != "abcd" || len(c.gets) != 1 {
		t.Fatalf("evicted between decoder ranges: %q %q, gets %v", prefix, suffix, c.gets)
	}
}

func TestManagedCacheAbandonsStalledOrDisplacedLease(t *testing.T) {
	for _, reason := range []string{"timeout", "reorder"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, c, f, m := managedHarness(t, 4)
				h.runtime.syncCache(t.Context())
				f.bridge.control.startAfter = time.Time{}
				src := &heldSource{c.assetController, map[string]*io.PipeWriter{}}
				f.source = src
				defer f.stopFlights()
				go f.prefetch(t.Context(), m)
				synctest.Wait()
				if reason == "reorder" {
					prev := m.Assets[0]
					prev.Priority = 1
					m.Assets = []appassets.Asset{testAsset(2, "next", 0), prev}
					m.Revision++
					activateAssets(t, h, f, m)
				} else {
					time.Sleep(11 * time.Second)
				}
				synctest.Wait()
				if c.leases != 1 || c.releases != 1 || len(f.flights) != 0 {
					t.Fatalf("writer held slot: leases %d releases %d", c.leases, c.releases)
				}
			})
		})
	}
}

func TestManagedCacheLeasePacesOneMbitAndPlaybackBypasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := managedHarness(t, 2<<20)
		data := strings.Repeat("x", 1_500_000)
		a := testAsset(2, data, 0)
		c.artifacts[a.SHA256] = []byte(data)
		m.Revision++
		m.Assets = []appassets.Asset{a}
		activateAssets(t, h, f, m)
		c.policy.BackgroundBytesPerSec = 125_000
		h.runtime.syncCache(t.Context())
		f.bridge.control.startAfter = time.Time{}
		start := time.Now()
		if err := f.prefetch(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d < 12*time.Second || d > 13*time.Second || c.leases != 2 {
			t.Fatalf("elapsed %v leases %d", d, c.leases)
		}
		m.Revision++
		m.Assets = []appassets.Asset{testAsset(1, "abcd", 0)}
		activateAssets(t, h, f, m)
		c.deny.Store(true)
		if err := f.prefetch(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if len(c.gets) != 1 {
			t.Fatal("downloaded after lease denial")
		}
		start = time.Now()
		w := bridgeRequest(f.bridge, f.token, "GET", playPath(t, f, m.Assets[0]), "", "")
		if w.Body.String() != "abcd" || time.Since(start) != 0 || c.leases != 3 {
			t.Fatalf("playback queued for permit: %d, leases %d", w.Code, c.leases)
		}
	})
}

func TestManagedCacheLeaseLossRetainsPrefix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := managedHarness(t, 64)
		h.runtime.syncCache(t.Context())
		f.bridge.control.startAfter = time.Time{}
		src := &heldSource{c.assetController, map[string]*io.PipeWriter{}}
		f.source = src
		defer f.stopFlights()
		a := m.Assets[0]
		done := make(chan error, 1)
		go func() { done <- f.prefetch(t.Context(), m) }()
		synctest.Wait()
		w := src.pipes[a.SHA256]
		if _, err := w.Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		c.deny.Store(true)
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if !errors.Is(<-done, context.Canceled) || c.leases != 2 {
			t.Fatal("continued after lease loss")
		}
		c.deny.Store(false)
		f.source = c
		if err := f.prefetch(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.gets, []string{"abcd", "cd"}) || f.resolve(a.ID, a.SHA256) == "" {
			t.Fatalf("prefix lost: %v", c.gets)
		}
	})
}

func TestManagedCacheMidWritePressureStreamsFromNextByte(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := managedHarness(t, 64)
		h.runtime.syncCache(t.Context())
		src := &heldSource{c.assetController, map[string]*io.PipeWriter{}}
		f.source = src
		defer f.stopFlights()
		a := m.Assets[0]
		path := playPath(t, f, a)
		result := make(chan string, 1)
		go func() { result <- bridgeRequest(f.bridge, f.token, "GET", path, "", "").Body.String() }()
		synctest.Wait()
		first := src.pipes[a.SHA256]
		if _, err := first.Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		h.runtime.syncCache(t.Context())
		if c.report.UsedBytes != 2 || c.report.ReservedBytes != 2 {
			t.Fatalf("report: %+v", c.report)
		}
		h.capacity.free = 0
		if _, err := first.Write([]byte("cd")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !slices.Equal(c.gets, []string{"abcd", "cd"}) {
			t.Fatalf("didn't resume stream: %v", c.gets)
		}
		h.capacity.free = 1 << 30
		f.bridge.control.startAfter = time.Time{}
		go f.prefetch(t.Context(), m)
		synctest.Wait()
		if c.leases != 0 || len(c.gets) != 2 {
			t.Fatalf("raced the streaming fallback: %v", c.gets)
		}
		if _, err := src.pipes[a.SHA256].Write([]byte("cd")); err != nil {
			t.Fatal(err)
		}
		if got := <-result; got != "abcd" {
			t.Fatalf("interrupted playback: %q", got)
		}
		h.runtime.syncCache(t.Context())
		if c.report.LastError == "" || c.report.ReservedBytes != 0 || c.report.UsedBytes != 2 {
			t.Fatalf("pressure: %+v", c.report)
		}
	})
}

func TestManagedCacheStreamingAliasReservesButDoesNotRace(t *testing.T) {
	h, c, f, m := managedHarness(t, 7)
	h.runtime.syncCache(t.Context())
	f.bridge.control.startAfter = time.Time{}
	a := m.Assets[0]
	alias, next, overflow := testAsset(2, "abcd", 2), testAsset(3, "end", 1), testAsset(4, "no", 3)
	alias.Streaming = true
	c.artifacts[next.SHA256] = []byte("end")
	c.artifacts[overflow.SHA256] = []byte("no")
	m.Revision++
	m.Assets = []appassets.Asset{alias, a, next, overflow}
	activateAssets(t, h, f, m)
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.gets, []string{"end"}) {
		t.Fatalf("raced active stream or stole reserved slot: %v", c.gets)
	}
	alias.Streaming = false
	m.Revision++
	m.Assets = []appassets.Asset{a, alias, next, overflow}
	activateAssets(t, h, f, m)
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.gets, []string{"end", "abcd"}) {
		t.Fatalf("next open: %v", c.gets)
	}
}

func TestManagedCacheClearInterruptsFillAndOffFencesNewWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := managedHarness(t, 64)
		h.runtime.syncCache(t.Context())
		f.bridge.control.startAfter = time.Time{}
		src := &heldSource{c.assetController, map[string]*io.PipeWriter{}}
		f.source = src
		defer f.stopFlights()
		a := m.Assets[0]
		go f.prefetch(t.Context(), m)
		synctest.Wait()
		w := src.pipes[a.SHA256]
		if _, err := w.Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		// Renew the signed authority without restarting a long download.
		m.Revision++
		activateAssets(t, h, f, m)
		synctest.Wait()
		if _, err := w.Write([]byte("c")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		c.policy.Enabled = false
		c.policy.ClearID = "clear"
		h.runtime.syncCache(t.Context())
		if _, err := w.Write([]byte("d")); err == nil {
			t.Fatal("old writer survived clear")
		}
		_ = f.prefetch(t.Context(), m)
		h.runtime.syncCache(t.Context())
		if len(c.gets) != 1 || c.report.ReclaimedBytes != 3 || c.report.ReservedBytes != 0 || c.report.UsedBytes != 0 || f.grant(a.ID, a.SHA256, true) != "" {
			t.Fatalf("clear + off: %+v, gets %v", c.report, c.gets)
		}
	})
}

func TestManagedCacheHandoffSurvivesClearBeforeFirstDecoderByte(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := managedHarness(t, 64)
		h.runtime.syncCache(t.Context())
		path := playPath(t, f, m.Assets[0])
		synctest.Wait()
		c.policy.ClearID = "between-promotion-and-play"
		h.runtime.syncCache(t.Context())
		h.runtime.syncCache(t.Context())
		if c.report.ProtectedBytes != 4 || c.report.ReclaimedBytes != 0 {
			t.Fatalf("clear evicted a pending decoder handoff: %+v", c.report)
		}
		if got := bridgeRequest(f.bridge, f.token, "GET", path, "", "").Body.String(); got != "abcd" || len(c.gets) != 1 {
			t.Fatalf("first read %q, transfers %v", got, c.gets)
		}
	})
}

func TestManagedCachePlayingAcrossDecoderGap(t *testing.T) {
	h, c, f, m := managedHarness(t, 64)
	h.runtime.syncCache(t.Context())
	f.bridge.control.startAfter = time.Time{}
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	a := m.Assets[0]
	path := f.resolve(a.ID, a.SHA256)
	if w := bridgeRequest(f.bridge, f.token, "GET", path, "", "bytes=0-1"); w.Body.String() != "ab" {
		t.Fatal("missing prefix")
	}
	c.policy.Enabled = false
	c.policy.ClearID = "clear"
	c.policy.MaxBytes = 2
	h.runtime.syncCache(t.Context())
	h.runtime.syncCache(t.Context())
	if w := bridgeRequest(f.bridge, f.token, "GET", path, "", "bytes=2-"); w.Body.String() != "cd" || c.report.ProtectedBytes != 4 || c.report.UsedBytes != 4 {
		t.Fatalf("decoder lost media: %s %+v", w.Body.String(), c.report)
	}
	m.Revision++
	m.Assets = []appassets.Asset{}
	activateAssets(t, h, f, m)
	h.runtime.syncCache(t.Context())
	if c.report.UsedBytes != 0 {
		t.Fatalf("did not trim after playback: %+v", c.report)
	}
}

func TestCacheRequiredReleaseResumesAndRechecks(t *testing.T) {
	h, disk := diskHarness(t, 4)
	ctrl := &assetController{fakeController: h.controller, interrupt: true}
	ctrl.artifacts = map[string][]byte{h.artifactDigest: []byte("live")}
	h.runtime.deps.Controller = ctrl
	if err := h.runtime.Reconcile(t.Context(), h.assignment(1, DeliveryCacheThenPlay)); err == nil {
		t.Fatal("truncated body accepted")
	}
	ctrl.interrupt = false
	h.capacity.free = 2
	if err := h.runtime.Reconcile(t.Context(), h.assignment(2, DeliveryCacheThenPlay)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ctrl.gets, []string{"li", "ve"}) {
		t.Fatalf("did not resume: %v", ctrl.gets)
	}
	obj, err := disk.Stat(h.artifactDigest)
	if err != nil {
		t.Fatal(err)
	}
	r := newHarness(t, []byte("live"), DeliveryCacheThenPlay)
	r.runtime.deps.CAS = disk
	if err := os.WriteFile(obj.Path, []byte("evil"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.runtime.Reconcile(t.Context(), r.assignment(1, DeliveryCacheThenPlay)); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(obj.Path); err != nil || string(b) != "live" || r.controller.downloads != 1 {
		t.Fatalf("stale direct hit: %s %v", b, err)
	}
}

func TestCachePressureFallsBackOnlyToSignedStream(t *testing.T) {
	h, _ := diskHarness(t, 32)
	payload := h.controller.envelope.Payload
	payload.Presentation = release.Presentation{}
	payload.Playback.AllowedDeliveryMode = []string{DeliveryCacheThenPlay, DeliveryStream}
	envelope, err := release.Sign("mixed", h.config.PublisherKeyID, payload, h.private)
	if err != nil {
		t.Fatal(err)
	}
	h.controller.envelope = envelope
	h.capacity.err = syscall.EIO
	for range 2 {
		if err := h.runtime.Reconcile(t.Context(), h.assignment(1, DeliveryCacheThenPlay)); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.runtime.renewActive(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.streamer.opens != 1 || h.streamer.renews != 1 || h.controller.downloads != 0 || h.renderer.starts != 1 {
		t.Fatalf("did not preserve stream: opens %d renews %d downloads %d starts %d", h.streamer.opens, h.streamer.renews, h.controller.downloads, h.renderer.starts)
	}
}

func TestManagedCacheLocalCeilingAndJitter(t *testing.T) {
	h, c, f, m := managedHarness(t, 256)
	h.runtime.assets.control.localLimit = 4
	h.runtime.syncCache(t.Context())
	f.bridge.control.startAfter = time.Now().Add(time.Minute)
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if len(c.gets) > 0 || c.leases != 0 {
		t.Fatal("background writer ignored jitter")
	}
	if w := bridgeRequest(f.bridge, f.token, "GET", playPath(t, f, m.Assets[0]), "", ""); w.Body.String() != "abcd" {
		t.Fatal("foreground read waited for jitter")
	}
	h.runtime.syncCache(t.Context())
	if c.report.BudgetBytes != 4 || c.report.UsedBytes != 4 || c.leases != 0 {
		t.Fatalf("effective limits %+v", c.report)
	}
}

func TestCacheClearReopenedJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	j, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	result := state.CacheClear{ID: "first", Reclaimed: 2, Protected: 5}
	if err = j.RecordCacheClear(result); err != nil {
		t.Fatal(err)
	}
	if err = j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if got, err := j.LastCacheClear(); err != nil || got != result {
		t.Fatalf("after restart: %+v %v", got, err)
	}
}
