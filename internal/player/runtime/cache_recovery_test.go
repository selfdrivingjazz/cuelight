package runtime

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

func TestCacheDamagedRequiredResumeRetriesSameAssignment(t *testing.T) {
	for _, body := range []string{"live", "evil"} {
		t.Run(body, func(t *testing.T) {
			h := newHarness(t, []byte("live"), DeliveryCacheThenPlay)
			root := t.TempDir()
			disk, err := localcas.New(root)
			if err != nil {
				t.Fatal(err)
			}
			ctrl := &assetController{fakeController: h.controller}
			ctrl.artifacts = map[string][]byte{h.artifactDigest: []byte(body)}
			h.runtime.deps.Controller, h.runtime.deps.CAS = ctrl, disk
			if err = os.WriteFile(filepath.Join(root, ".tmp", "prefetch-"+h.artifactDigest), []byte("XX"), 0600); err != nil {
				t.Fatal(err)
			}
			err = h.runtime.Reconcile(t.Context(), h.assignment(1, DeliveryCacheThenPlay))
			if !slices.Equal(ctrl.gets, []string{body[2:], body}) {
				t.Fatalf("not exactly one clean retry in the same reconciliation: %v", ctrl.gets)
			}
			if body == "evil" {
				if err == nil || h.renderer.starts != 0 {
					t.Fatal("played content that failed both hashes")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(h.renderer.current.Path); err != nil || string(b) != "live" || h.renderer.starts != 1 {
				t.Fatalf("wrong playback after repair: %q %v", b, err)
			}
		})
	}
}

func TestCacheRecoveredBytesNeverReachDecoderBeforeVerification(t *testing.T) {
	for _, kind := range []string{"prefix", "seek", "damaged final", "active recovery"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, c, f, m := managedHarness(t, 64)
				a := m.Assets[0]
				root := t.TempDir()
				disk, err := localcas.New(root)
				if err != nil {
					t.Fatal(err)
				}
				f.cache, h.runtime.deps.CAS = disk, disk
				name, data := "prefetch-"+a.SHA256, "XX"
				if kind == "seek" {
					name, data = "seek-"+a.SHA256+"-2", "XX\x00d"
				}
				path := filepath.Join(root, ".tmp", name)
				if kind == "damaged final" {
					path = filepath.Join(root, "sha256", a.SHA256[:2], a.SHA256)
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					data = "xxxx"
				}
				if err = os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				h.runtime.syncCache(t.Context())
				src := &heldSource{c.assetController, map[string]*io.PipeWriter{}}
				f.source = src
				defer f.stopFlights()
				want := []string{"abcd"}
				if kind == "active recovery" {
					f.bridge.control.startAfter = time.Time{}
					f.mu.Lock()
					f.startFlightLocked(a, false)
					f.mu.Unlock()
					synctest.Wait()
					want = []string{"cd", "abcd"}
				}
				start := time.Now()
				handle := playPath(t, f, a)
				if time.Since(start) >= 5*time.Second {
					t.Fatal("playback blocked on verification")
				}
				synctest.Wait()
				if kind != "active recovery" && c.leases != 0 {
					t.Fatalf("playback borrowed a background permit (%d requests)", c.leases)
				}
				if f.resolve(a.ID, a.SHA256) != "" || !slices.Equal(c.gets, want) {
					t.Fatalf("did not start a single fresh transfer: %v", c.gets)
				}
				pipe := src.pipes[a.SHA256]
				if _, err := io.WriteString(pipe, "abcd"); err != nil {
					t.Fatal(err)
				}
				pipe.Close()
				synctest.Wait()
				got := bridgeRequest(f.bridge, f.token, "GET", handle, "", "")
				if got.Code != 200 || got.Body.String() != "abcd" {
					t.Fatalf("wrong decoder bytes: %d %q", got.Code, got.Body.String())
				}
			})
		})
	}
}
