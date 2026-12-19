package runtime

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
)

type countedAssetSource struct {
	*assetController
	polls atomic.Int32
}

func (c *countedAssetSource) GetAppAssets(ctx context.Context) (*appassets.Envelope, time.Time, error) {
	c.polls.Add(1)
	return c.assetController.GetAppAssets(ctx)
}

func TestAppAssetRapidFlipsCoalesceWithoutBlockingHits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := assetHarness(t, 64)
		if _, err := h.runtime.deps.Journal.AcceptGeneration(uint64(m.Generation), m.ReleaseDigest); err != nil {
			t.Fatal(err)
		}
		a, b := m.Assets[0], testAsset(2, "next", 0)
		c.artifacts[b.SHA256] = []byte("next")
		c.envelope = signAssets(t, h, m)
		src := &countedAssetSource{assetController: c}
		f.source = src
		f.ctx, f.cancel = context.WithCancel(t.Context())
		f.wake, f.done = make(chan struct{}, 1), make(chan struct{})
		f.bridge.live.Store(f)
		go f.run()
		defer h.runtime.stopAssets()
		synctest.Wait()
		start := time.Now()
		for i := range 6 {
			old := f.resolve(a.ID, a.SHA256)
			if old == "" {
				t.Fatal("missing verified hit")
			}
			m.Revision++
			m.Assets = []appassets.Asset{b}
			e := signAssets(t, h, m)
			c.mu.Lock()
			c.envelope = e
			c.mu.Unlock()
			body := fmt.Sprintf(`{"id":%q,"sha256":%q}`, b.ID, b.SHA256)
			const burst = 24
			results := make(chan int, burst)
			flip := time.Now()
			for range burst {
				go func() { results <- bridgeRequest(f.bridge, f.token, "POST", "/play", body, "").Code }()
			}
			synctest.Wait()
			// A still-authorized disk hit does not queue behind the refresh.
			warm := playPath(t, f, a)
			if got := bridgeRequest(f.bridge, f.token, "GET", warm, "", ""); got.Code != 200 || !time.Now().Equal(flip) {
				t.Fatalf("warm hit blocked or failed: status=%d elapsed=%v", got.Code, time.Since(flip))
			}
			for range burst {
				if code := <-results; code != 200 {
					t.Fatalf("newly authorized playback status %d", code)
				}
			}
			synctest.Wait()
			if elapsed := time.Since(flip); elapsed < 150*time.Millisecond || elapsed > 200*time.Millisecond {
				t.Fatalf("authorization took %v", elapsed)
			}
			if n := src.polls.Load(); n != int32(i+2) {
				t.Fatalf("%d polls for %d bursts plus startup", n, i+1)
			}
			for _, path := range []string{old, warm} {
				if bridgeRequest(f.bridge, f.token, "GET", path, "", "").Code != 404 {
					t.Fatal("replaced grant survived")
				}
			}
			a, b = b, a
		}
		if len(c.gets) != 2 {
			t.Fatalf("scope changes redownloaded files: %v", c.gets)
		}
		path := playPath(t, f, a)
		c.mu.Lock()
		c.envelope = nil
		c.mu.Unlock()
		time.Sleep(10*time.Second - time.Since(start))
		synctest.Wait()
		if bridgeRequest(f.bridge, f.token, "GET", path, "", "").Code != 404 {
			t.Fatal("periodic withdrawal missed its original deadline")
		}
	})
}

func TestAppAssetReauthorizedFileNeedsNoSecondVerificationPass(t *testing.T) {
	h, _, f, m := assetHarness(t, 64)
	activateAssets(t, h, f, m)
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	a := m.Assets[0]
	old := f.resolve(a.ID, a.SHA256)
	m.Revision++
	m.Assets = []appassets.Asset{}
	activateAssets(t, h, f, m)
	if f.resolve(a.ID, a.SHA256) != "" || f.grant(a.ID, a.SHA256, true) != "" {
		t.Fatal("cached bytes authorized outside manifest")
	}
	m.Revision++
	m.Assets = []appassets.Asset{a}
	activateAssets(t, h, f, m)
	path := f.resolve(a.ID, a.SHA256)
	if path == "" || path == old || bridgeRequest(f.bridge, f.token, "GET", old, "", "").Code != 404 {
		t.Fatal("reauthorization did not issue a fresh, immediately usable grant")
	}
	if w := bridgeRequest(f.bridge, f.token, "GET", path, "", ""); w.Code != 200 || w.Body.String() != "abcd" {
		t.Fatal("verified file was not immediately readable")
	}
}
