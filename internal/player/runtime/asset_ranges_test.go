package runtime

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

func TestAppAssetPlaybackLateSeek(t *testing.T) {
	testPlaybackSeek(t, false)
}

func TestAppAssetPlaybackBackwardSeek(t *testing.T) {
	testPlaybackSeek(t, true)
}

// A decoder first opens the header, then seeks twenty minutes into a
// thirty-minute programme. Scale the bitrate, not the HTTP or CAS path.
func testPlaybackSeek(t *testing.T, backward bool) {
	t.Helper()
	const rate = 1024 // bytes per second
	const prefix = 6 * 60 * rate
	const seek = 20 * 60 * rate
	const tailStop = seek + 64<<10
	data := strings.Repeat("a", prefix) + strings.Repeat("b", seek-prefix) + strings.Repeat("c", 10*60*rate)
	h, _, f, m := assetHarness(t, 8<<20)
	a := testAsset(1, data, 0)
	m.Assets = []appassets.Asset{a}
	activateAssets(t, h, f, m)
	ready, finish := make(chan struct{}), make(chan struct{})
	tailRange, tailEnd, wantGets := fmt.Sprintf("bytes=%d-", seek), len(data), int32(3)
	if backward {
		tailRange, tailEnd, wantGets = fmt.Sprintf("bytes=%d-%d", seek, tailStop-1), tailStop, 4
	}
	var gets atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player/artifacts/"+a.SHA256+"/content" || len(r.TLS.PeerCertificates) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"movie"`)
		if r.Method == "HEAD" {
			w.Header().Set("Content-Length", fmt.Sprint(a.Bytes))
			return
		}
		n := gets.Add(1)
		switch n {
		case 1:
			if r.Header.Get("Range") != "" {
				t.Error("expected sequential fill")
			}
			w.Header().Set("Content-Length", fmt.Sprint(a.Bytes))
			io.WriteString(w, data[:prefix])
			w.(http.Flusher).Flush()
			close(ready)
			<-r.Context().Done() // This response can never reach the decoder's requested position.
			return
		case 2:
			if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", seek) {
				t.Errorf("seek range %q", r.Header.Get("Range"))
			}
			if backward {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", seek, len(data)-1, len(data)))
				w.Header().Set("Content-Length", fmt.Sprint(len(data)-seek))
				w.WriteHeader(http.StatusPartialContent)
				io.WriteString(w, data[seek:tailStop])
				w.(http.Flusher).Flush()
				<-r.Context().Done() // Only the backward seek can unblock this tail.
				return
			}
		case 3:
			if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-%d", prefix, seek-1) {
				t.Errorf("gap range %q", r.Header.Get("Range"))
			}
		case 4:
			if !backward || r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", tailStop) {
				t.Errorf("remaining tail range %q", r.Header.Get("Range"))
			}
		default:
			t.Errorf("unexpected upstream request %d", n)
			http.NotFound(w, r)
			return
		}
		if n == wantGets {
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(data))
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
	f.ctx, f.cancel = context.WithTimeout(t.Context(), 4*time.Second)
	defer f.stopFlights()
	defer f.cancel()
	prefetched := make(chan error, 1)
	go func() { prefetched <- f.prefetch(f.ctx, m) }()
	select {
	case <-ready:
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	path := playPath(t, f, a)
	first := bridgeRequest(f.bridge, f.token, "GET", path, "", fmt.Sprintf("bytes=0-%d", prefix-1))
	if first.Code != 206 || first.Body.String() != data[:prefix] {
		t.Fatal("sequential prefix wasn't readable")
	}
	tail := bridgeRequest(f.bridge, f.token, "GET", path, "", tailRange)
	if tail.Code != 206 || tail.Body.String() != data[seek:tailEnd] || tail.Header().Get("ETag") != "" {
		t.Fatalf("late seek failed: status %d, got %d bytes", tail.Code, tail.Body.Len())
	}
	if backward {
		// The first 64 bytes are already buffered. The next read must
		// interrupt the detached tail to fetch the gap, not wait for EOF.
		const start, end = prefix - 64, prefix + 4096
		back := bridgeRequest(f.bridge, f.token, "GET", path, "", fmt.Sprintf("bytes=%d-%d", start, end-1))
		if back.Code != 206 || back.Body.String() != data[start:end] {
			t.Fatalf("backward seek stalled at gap: status %d, got %d bytes", back.Code, back.Body.Len())
		}
	}
	if f.resolve(a.ID, a.SHA256) != "" {
		t.Fatal("published sparse object as complete")
	}
	close(finish)
	if err := <-prefetched; err != nil {
		t.Fatal(err)
	}
	warm := f.resolve(a.ID, a.SHA256)
	if warm == "" || gets.Load() != wantGets || f.bridge.fetched.Load() != a.Bytes {
		t.Fatalf("hit=%v requests=%d bytes=%d want %d", warm != "", gets.Load(), f.bridge.fetched.Load(), a.Bytes)
	}
	if got := bridgeRequest(f.bridge, f.token, "GET", warm, "", ""); got.Body.String() != data || got.Header().Get("ETag") != `"`+a.SHA256+`"` {
		t.Fatal("verified object not reassembled in byte order")
	}
}

type heldDenial struct {
	*assetController
	deny             string
	started, release chan struct{}
}

func (s heldDenial) HeadArtifact(ctx context.Context, digest string) (client.ArtifactMetadata, error) {
	if digest != s.deny {
		return s.assetController.HeadArtifact(ctx, digest)
	}
	close(s.started)
	<-s.release
	return client.ArtifactMetadata{}, &client.StatusError{StatusCode: http.StatusForbidden}
}

func TestAppAssetDenialBoundToOriginatingManifest(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement=%t", replace), func(t *testing.T) {
			h, c, f, m := assetHarness(t, 64)
			a, next := m.Assets[0], testAsset(2, "next", 0)
			activateAssets(t, h, f, m)
			c.artifacts[next.SHA256] = []byte("next")
			src := heldDenial{c, a.SHA256, make(chan struct{}), make(chan struct{})}
			f.source = src
			old := m
			result := make(chan error, 1)
			go func() { result <- f.prefetch(t.Context(), old) }()
			<-src.started
			if replace {
				m.Revision++
				m.Assets = []appassets.Asset{next}
				activateAssets(t, h, f, m)
			}
			close(src.release)
			if err := <-result; !accessDenied(err) {
				t.Fatalf("unexpected result %v", err)
			}
			if replace {
				// A new feed must be able to repeat the exact revision after a reboot.
				f.current = nil
				activateAssets(t, h, f, m)
				if err := f.prefetch(t.Context(), m); err != nil || f.resolve(next.ID, next.SHA256) == "" {
					t.Fatalf("stale denial revoked replacement: %v", err)
				}
			} else if f.accept(signAssets(t, h, m), m.IssuedAt) || f.grant(a.ID, a.SHA256, true) != "" {
				t.Fatal("current denial did not withdraw authority")
			}
		})
	}
}

func TestAppAssetPlaybackKeepsAuthorizedAlias(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c, f, m := assetHarness(t, 32)
		a, b := m.Assets[0], testAsset(2, "abcd", 1)
		m.Assets = []appassets.Asset{a, b}
		activateAssets(t, h, f, m)
		src := &heldSource{c, map[string]*io.PipeWriter{}}
		f.source = src
		defer f.stopFlights()
		start := func(a appassets.Asset) chan string {
			path := playPath(t, f, a)
			result := make(chan string, 1)
			go func() { result <- bridgeRequest(f.bridge, f.token, "GET", path, "", "").Body.String() }()
			synctest.Wait()
			return result
		}
		first, second := start(a), start(b)
		if _, err := src.pipes[a.SHA256].Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		m.Revision++
		m.Assets = []appassets.Asset{b}
		activateAssets(t, h, f, m)
		if got := <-first; got != "ab" {
			t.Fatalf("revoked reader got %q", got)
		}
		if _, err := src.pipes[a.SHA256].Write([]byte("cd")); err != nil {
			t.Fatal(err)
		}
		if got := <-second; got != "abcd" || len(c.gets) != 1 || f.resolve(b.ID, b.SHA256) == "" || f.resolve(a.ID, a.SHA256) != "" {
			t.Fatalf("retained alias: %q gets=%v", got, c.gets)
		}
	})
}

func TestAppAssetResumeWithOnlySuffixSpace(t *testing.T) {
	h, c, f, m := assetHarness(t, 32)
	activateAssets(t, h, f, m)
	a := m.Assets[0]
	c.interrupt = true
	if err := f.prefetch(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if _, err := f.cache.Stat(a.SHA256); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial published")
	}
	h.capacity.free = prefetchReserve + 2
	c.interrupt = false
	if err := f.prefetch(t.Context(), m); err != nil || !slices.Equal(c.gets, []string{"ab", "cd"}) || f.resolve(a.ID, a.SHA256) == "" {
		t.Fatalf("resume failed: %v gets=%v", err, c.gets)
	}
}
