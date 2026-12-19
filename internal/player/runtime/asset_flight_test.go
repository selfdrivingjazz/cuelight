package runtime

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

func playPath(t *testing.T, f *assetFeed, a appassets.Asset) string {
	t.Helper()
	w := bridgeRequest(f.bridge, f.token, "POST", "/play", fmt.Sprintf(`{"id":%q,"sha256":%q}`, a.ID, a.SHA256), "")
	var v struct{ Path string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || !strings.HasPrefix(v.Path, "/content/") {
		t.Fatalf("play status %d: %s", w.Code, w.Body.String())
	}
	return v.Path
}

// Exercise the actual mTLS artifact client and loopback range server. Control
// withholds the tail until playback has consumed bytes from the growing file.
func TestAppAssetPlaybackCoalesces(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		prefetchFirst, corrupt bool
	}{
		{"join prefetch", true, false}, {"play first", false, false}, {"corrupt tail", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, f, m := assetHarness(t, 1<<20)
			prefix := strings.Repeat("12345678", 2048)
			a := testAsset(1, prefix+"tail", 0)
			m.Assets = []appassets.Asset{a}
			activateAssets(t, h, f, m)
			var gets atomic.Int32
			started, finish := make(chan struct{}), make(chan struct{})
			origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/player/artifacts/"+a.SHA256+"/content" || len(r.TLS.PeerCertificates) == 0 {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Length", fmt.Sprint(a.Bytes))
				w.Header().Set("ETag", `"source"`)
				if r.Method == "HEAD" {
					return
				}
				if gets.Add(1) != 1 {
					t.Error("duplicate upstream body")
					return
				}
				io.WriteString(w, prefix)
				w.(http.Flusher).Flush()
				close(started)
				select {
				case <-r.Context().Done():
					return
				case <-finish:
				}
				if tc.corrupt {
					io.WriteString(w, "evil")
				} else {
					io.WriteString(w, "tail")
				}
			}))
			origin.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
			origin.StartTLS()
			defer origin.Close()
			ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
			control, err := client.New(client.Config{BaseURL: origin.URL, ServerCAPEM: ca, NodeCertificate: &origin.TLS.Certificates[0]})
			if err != nil {
				t.Fatal(err)
			}
			defer control.CloseIdleConnections()
			f.source = control
			loop := httptest.NewServer(h.runtime.AppAssetsHandler())
			defer loop.Close()
			f.ctx, f.cancel = context.WithTimeout(t.Context(), 5*time.Second)
			defer f.stopFlights()
			defer f.cancel()
			path := playPath(t, f, a)
			get := func(byteRange string) *http.Response {
				t.Helper()
				r, _ := http.NewRequestWithContext(f.ctx, "GET", loop.URL+path, nil)
				r.Header.Set("Authorization", "Bearer "+f.token)
				r.Header.Set("Range", byteRange)
				resp, err := loop.Client().Do(r)
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != 206 || resp.Header.Get("ETag") != "" || resp.Header.Get("X-Cuelight-Streaming") != a.SHA256 {
					resp.Body.Close()
					t.Fatalf("invalid provisional response %d %v", resp.StatusCode, resp.Header)
				}
				return resp
			}
			prefetched := make(chan error, 1)
			prefetch := func() { prefetched <- f.prefetch(f.ctx, m) }
			if tc.prefetchFirst {
				go prefetch()
				select {
				case <-started:
				case <-f.ctx.Done():
					t.Fatal(f.ctx.Err())
				}
			}
			full := get("bytes=0-")
			defer full.Body.Close()
			buf := make([]byte, 4096)
			if _, err := io.ReadFull(full.Body, buf); err != nil || string(buf) != prefix[:len(buf)] {
				t.Fatalf("prefix: %v", err)
			}
			if !tc.prefetchFirst {
				go prefetch()
			}
			seek := get("bytes=5-8")
			data, err := io.ReadAll(seek.Body)
			seek.Body.Close()
			if err != nil || string(data) != "6781" || seek.Header.Get("Content-Range") != fmt.Sprintf("bytes 5-8/%d", a.Bytes) {
				t.Fatalf("seek: %q %v", data, err)
			}
			if f.resolve(a.ID, a.SHA256) != "" {
				t.Fatal("partial became a cache hit")
			}
			tail := get("bytes=-4")
			defer tail.Body.Close()
			close(finish)
			rest, readErr := io.ReadAll(full.Body)
			last, tailErr := io.ReadAll(tail.Body)
			if err := <-prefetched; err != nil {
				t.Fatal(err)
			}
			if gets.Load() != 1 || f.bridge.fetches.Load() != 1 || f.bridge.fetched.Load() != a.Bytes {
				t.Fatalf("upstream gets=%d bytes=%d", gets.Load(), f.bridge.fetched.Load())
			}
			warm := f.resolve(a.ID, a.SHA256)
			if tc.corrupt {
				if readErr == nil || tailErr == nil || warm != "" {
					t.Fatalf("corrupt stream finished or was cached: errors %v %v hit %t", readErr, tailErr, warm != "")
				}
				if _, err := f.cache.Stat(a.SHA256); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("corrupt canonical object: %v", err)
				}
				return
			}
			if readErr != nil || tailErr != nil || string(last) != "tail" || string(rest) != prefix[len(buf):]+"tail" || warm == "" || warm == path {
				t.Fatalf("publication failed: %v %v %d", readErr, tailErr, len(rest))
			}
			for _, p := range []string{warm, path} {
				w := bridgeRequest(f.bridge, f.token, "GET", p, "", "bytes=-4")
				if w.Code != 206 || w.Body.String() != "tail" || w.Header().Get("ETag") != `"`+a.SHA256+`"` || w.Header().Get("X-Cuelight-Streaming") != "" {
					t.Fatal("missing verified replay")
				}
			}
		})
	}
}

type heldSource struct {
	*assetController
	pipes map[string]*io.PipeWriter
}

func (s *heldSource) GetArtifact(ctx context.Context, digest string, requested *client.ByteRange, etag string) (client.ArtifactContent, error) {
	body, err := s.assetController.GetArtifact(ctx, digest, requested, etag)
	if err != nil {
		return body, err
	}
	body.Body.Close()
	r, w := io.Pipe()
	s.pipes[digest] = w
	context.AfterFunc(ctx, func() { w.CloseWithError(ctx.Err()) })
	body.Body = r
	return body, nil
}

func TestAppAssetPlaybackPreemptsSpeculationAndCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := assetHarness(t, 32)
		old, live, other := m.Assets[0], testAsset(2, "live", 1), testAsset(3, "more", 2)
		c.artifacts[live.SHA256], c.artifacts[other.SHA256] = []byte("live"), []byte("more")
		m.Assets = []appassets.Asset{old, live, other}
		activateAssets(t, h, f, m)
		src := &heldSource{c, map[string]*io.PipeWriter{}}
		f.source = src
		defer f.stopFlights()
		go f.prefetch(t.Context(), m)
		synctest.Wait()
		if _, err := src.pipes[old.SHA256].Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		path := playPath(t, f, live)
		stream := func(ctx context.Context, path string) *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
			r.Header.Set("Authorization", "Bearer "+f.token)
			w := httptest.NewRecorder()
			go f.bridge.ServeHTTP(w, r)
			synctest.Wait()
			return w
		}
		ctx, cancel := context.WithCancel(t.Context())
		one := stream(ctx, path)
		if _, err := src.pipes[old.SHA256].Write([]byte("cd")); err == nil {
			t.Fatal("speculation did not yield to playback")
		}
		if _, err := src.pipes[live.SHA256].Write([]byte("li")); err != nil {
			t.Fatal(err)
		}
		two := stream(t.Context(), path)
		cancel()
		synctest.Wait()
		if one.Body.String() != "li" || two.Body.String() != "li" || len(c.gets) != 2 {
			t.Fatalf("shared prefixes: %q %q requests=%v", one.Body.String(), two.Body.String(), c.gets)
		}
		// Reservations must include the unwritten tail and survive even a
		// zero-grace cleanup of interrupted speculative downloads.
		if err := f.cache.PrepareCache(localcas.CachePlan{MaxBytes: 4, Required: 1, Available: 100, Now: f.clock.Now().Add(2 * time.Hour)}); !errors.Is(err, localcas.ErrCacheFull) {
			t.Fatalf("evicted growing file: %v", err)
		}
		time.Sleep(2 * time.Second)
		if _, err := src.pipes[live.SHA256].Write([]byte("ve")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if two.Body.String() != "live" || one.Body.String() != "li" {
			t.Fatal("one cancelled request killed another reader")
		}
		ctx, cancel = context.WithCancel(t.Context())
		stream(ctx, playPath(t, f, other))
		cancel()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if _, err := src.pipes[other.SHA256].Write([]byte("more")); err == nil {
			t.Fatal("unused playback kept fetching")
		}
	})
}

func TestAppAssetPlaybackRefreshKeepsWatchedTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := assetHarness(t, 32)
		if _, err := h.runtime.deps.Journal.AcceptGeneration(uint64(m.Generation), m.ReleaseDigest); err != nil {
			t.Fatal(err)
		}
		src := &heldSource{c, map[string]*io.PipeWriter{}}
		f.source = src
		f.ctx, f.cancel = context.WithCancel(t.Context())
		f.wake, f.done = make(chan struct{}, 1), make(chan struct{})
		f.bridge.live.Store(f)
		go f.run()
		defer h.runtime.stopAssets()
		synctest.Wait() // initial empty manifest
		a := m.Assets[0]
		publish := func() {
			e := signAssets(t, h, m)
			c.mu.Lock()
			c.envelope = e
			c.mu.Unlock()
		}
		publish()
		start := time.Now()
		path := playPath(t, f, a)
		if time.Since(start) >= 5*time.Second {
			t.Fatal("waited for periodic poll instead of refreshing after nomination")
		}
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { result <- bridgeRequest(f.bridge, f.token, "GET", path, "", "") }()
		synctest.Wait()
		if _, err := src.pipes[a.SHA256].Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		m.Revision++
		m.Assets = []appassets.Asset{a}
		m.Assets[0].Priority = 1
		publish()
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if _, err := src.pipes[a.SHA256].Write([]byte("cd")); err != nil {
			t.Fatal(err)
		}
		got := <-result
		if got.Body.String() != "abcd" || len(c.gets) != 1 {
			t.Fatalf("refresh interrupted playback: %q requests=%v", got.Body.String(), c.gets)
		}
	})
}

func TestAppAssetPlaybackPressureAndWithdrawal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := assetHarness(t, 16)
		a := m.Assets[0]
		activateAssets(t, h, f, m)
		path := playPath(t, f, a)
		h.capacity.free = prefetchReserve
		if got := bridgeRequest(f.bridge, f.token, "GET", path, "", ""); got.Code != 404 || len(c.gets) != 0 {
			t.Fatalf("pressure: %d gets=%v", got.Code, c.gets)
		}
		h.capacity.free = 1 << 30
		if got := bridgeRequest(f.bridge, f.token, "GET", path, "", "bytes=20-"); got.Code != 416 || len(c.gets) != 0 {
			t.Fatal("invalid seek started a transfer")
		}
		src := &heldSource{c, map[string]*io.PipeWriter{}}
		f.source = src
		defer f.stopFlights()
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { result <- bridgeRequest(f.bridge, f.token, "GET", path, "", "") }()
		synctest.Wait()
		if _, err := src.pipes[a.SHA256].Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.withdraw()
		if got := <-result; got.Body.String() != "ab" || f.resolve(a.ID, a.SHA256) != "" {
			t.Fatal("withdrawal did not cut off reader")
		}
		if got := bridgeRequest(f.bridge, f.token, "GET", path, "", ""); got.Code != 404 {
			t.Fatal("withdrew list but retained playback grant")
		}
	})
}
