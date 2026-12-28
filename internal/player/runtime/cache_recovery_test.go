package runtime

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"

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
	for _, kind := range []string{"prefix", "seek"} {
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
				if err = os.WriteFile(filepath.Join(root, ".tmp", name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				h.runtime.syncCache(t.Context())
				src := &heldSource{c.assetController, map[string]*io.PipeWriter{}}
				f.source = src
				defer f.stopFlights()
				grant := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					grant <- bridgeRequest(f.bridge, f.token, "POST", "/play", fmt.Sprintf(`{"id":%q,"sha256":%q}`, a.ID, a.SHA256), "")
				}()
				for _, chunk := range []string{"cd", "abcd"} {
					synctest.Wait()
					select {
					case w := <-grant:
						t.Fatalf("premature playback response: %d %s", w.Code, w.Body)
					default:
					}
					if f.resolve(a.ID, a.SHA256) != "" {
						t.Fatal("corrupt prefix became a verified hit")
					}
					pipe := src.pipes[a.SHA256]
					if pipe == nil {
						t.Fatalf("missing upstream for %q: %v", chunk, c.gets)
					}
					if _, err := io.WriteString(pipe, chunk); err != nil {
						t.Fatal(err)
					}
				}
				w := <-grant
				var v struct{ Path string }
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || !slices.Equal(c.gets, []string{"cd", "abcd"}) {
					t.Fatalf("repair failed: %d %s %v", w.Code, w.Body, c.gets)
				}
				got := bridgeRequest(f.bridge, f.token, "GET", v.Path, "", "")
				if got.Code != 200 || got.Body.String() != "abcd" {
					t.Fatalf("wrong decoder bytes: %d %q", got.Code, got.Body.String())
				}
			})
		})
	}
}
