package runtime

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
)

// AppAssetsHandler serves the desktop main process over the existing
// loopback server. A path alone grants nothing. Never allow browser CORS.
func (r *Reconciler) AppAssetsHandler() http.Handler { return &r.assets }

type assetGrant struct {
	asset    appassets.Asset
	expires  time.Time
	playback bool
	managed  bool
}

func (b *assetBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	f := b.live.Load()
	if f == nil || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+f.token)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.RawQuery != "" || r.URL.RawPath != "" || r.Header.Get("Origin") != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodPost && (r.URL.Path == "/resolve" || r.URL.Path == "/play") {
		var key struct {
			ID     string `json:"id"`
			SHA256 string `json:"sha256"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if dec.Decode(&key) != nil || dec.Decode(new(any)) != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var path string
		if r.URL.Path == "/play" {
			path = f.grant(key.ID, key.SHA256, true)
			if path == "" {
				f.refreshForPlay(r.Context())
				path = f.grant(key.ID, key.SHA256, true)
			}
			if path != "" && !f.preparePlayback(r.Context(), path) {
				path = ""
			}
		} else {
			path = f.resolve(key.ID, key.SHA256)
			if path == "" {
				b.misses.Add(1)
			} else {
				b.hits.Add(1)
			}
		}
		if path == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"path": path})
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		f.serveContent(w, r)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

// The web app may replace a working stream as soon as /play succeeds.
// Reserve the actual space before handing out a cold managed handle.
func (f *assetFeed) preparePlayback(ctx context.Context, path string) bool {
	f.mu.Lock()
	g, ok := f.grants[path]
	if !ok || !g.managed {
		f.mu.Unlock()
		return ok
	}
	if f.verified[g.asset.SHA256] != nil {
		if _, release, hit := f.openLocked(g.asset); hit {
			f.mu.Unlock()
			// Cover the handoff to the first decoder request even if a
			// second transport (audio or picture) starts at the same cut.
			time.AfterFunc(5*time.Second, release)
			return true
		}
	}
	// Cover the gap between CAS promotion (which drops the writer's
	// reservation) and the first decoder byte (which pins playback).
	if f.handoffs == nil {
		f.handoffs = make(map[string]int)
	}
	f.handoffs[g.asset.SHA256]++
	f.mu.Unlock()
	reader := &progressiveReader{ctx: ctx}
	release := func() {
		reader.close()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.handoffs[g.asset.SHA256]--
		if f.handoffs[g.asset.SHA256] == 0 {
			delete(f.handoffs, g.asset.SHA256)
		}
	}
	if !reader.open(f, g.asset) {
		release()
		return false
	}
	f.mu.Lock()
	valid := f.allowedLocked(g.asset) && !reader.flight.streamOnly
	f.mu.Unlock()
	if !valid {
		release()
		return false
	}
	// The first GET joins the same flight. Close our provisional reader
	// even when the tab changed channel before it could use the URL.
	time.AfterFunc(5*time.Second, release)
	return true
}

func (f *assetFeed) allowedLocked(asset appassets.Asset) bool {
	return f.authorizedLocked(asset, true)
}

// Upstream transfers belong to immutable bytes; downstream grants additionally
// require the exact media ID. Multiple signed IDs can refer to one file.
func (f *assetFeed) allowedContentLocked(asset appassets.Asset) bool {
	return f.authorizedLocked(asset, false)
}

func (f *assetFeed) authorizedLocked(asset appassets.Asset, requireID bool) bool {
	if !f.validLocked() {
		return false
	}
	a := f.byDigest[asset.SHA256]
	if requireID {
		a = f.byID[asset.ID]
	}
	return a.SHA256 == asset.SHA256 && a.MIME == asset.MIME && a.Bytes == asset.Bytes
}

func (f *assetFeed) resolve(id, digest string) string {
	return f.grant(id, digest, false)
}

func (f *assetFeed) grant(id, digest string, playback bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.validLocked() || !playback && f.verified[digest] == nil {
		return ""
	}
	if a, ok := f.byID[id]; ok && a.SHA256 == digest {
		policy := f.policy()
		if !playback || f.paused || !policy.Enabled {
			_, release, ok := f.openLocked(a)
			if !ok {
				return ""
			}
			release()
		} else if f.current.Manifest.V == 2 && f.verified[digest] == nil && f.flights[digest] == nil {
			// A handle replaces a playing stream at a wrap. Don't hand out
			// a cold URL that we already know cannot be served. Admission
			// rechecks current space, including reclaimable bytes, before reply.
			if !f.retainLocked(a, policy.MaxBytes) {
				return ""
			}
			if free, err := f.capacity.AvailableBytes(f.ctx); err != nil || free < policy.MinFreeBytes {
				return ""
			}
		}
		// A warm-only handle may never gain access to provisional data.
		// At most one live path per asset and mode.
		now := f.clock.Now()
		path := ""
		for p, g := range f.grants {
			if !g.managed && !now.Before(g.expires) {
				delete(f.grants, p)
			} else if g.asset.ID == id && g.playback == playback {
				path = p
			}
		}
		if path == "" {
			path = "/content/" + opaqueToken()
		}
		f.grants[path] = assetGrant{a, now.Add(5 * time.Minute), playback, f.current.Manifest.V == 2}
		return path
	}
	return ""
}

func (f *assetFeed) openLocked(a appassets.Asset) (*os.File, func(), bool) {
	file, release, err := f.cache.OpenPinned(a.SHA256)
	if err != nil {
		delete(f.verified, a.SHA256)
		return nil, nil, false
	}
	info, err := file.Stat()
	if err != nil || info.Size() != a.Bytes || !sameObject(info, f.verified[a.SHA256]) {
		delete(f.verified, a.SHA256)
		release()
		return nil, nil, false
	}
	return file, release, true
}

func playbackKind(a appassets.Asset) string {
	if strings.HasPrefix(a.MIME, "audio/") {
		return "audio"
	}
	return "picture"
}

func (f *assetFeed) serveContent(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	g, ok := f.grants[r.URL.Path]
	if !ok || !f.allowedLocked(g.asset) || !g.managed && !f.clock.Now().Before(g.expires) {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	file, release, ok := f.openLocked(g.asset)
	f.mu.Unlock()
	writer := assetWriter{ResponseWriter: w, feed: f, asset: g.asset}
	if ok {
		defer release()
		w.Header().Set("Content-Type", g.asset.MIME)
		w.Header().Set("ETag", `"`+g.asset.SHA256+`"`)
		http.ServeContent(writer, r, "", time.Time{}, file)
		return
	}
	if !g.playback {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if strings.Contains(r.Header.Get("Range"), ",") {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	// Report only the signed identity, not a strong validator for bytes
	// still being verified. HEAD and invalid ranges need no upstream GET.
	w.Header().Set("Content-Type", g.asset.MIME)
	w.Header().Set("X-Cuelight-Streaming", g.asset.SHA256)
	reader := &progressiveReader{ctx: r.Context()}
	if r.Method == http.MethodGet {
		writer.stream = reader
		defer reader.close()
	}
	http.ServeContent(writer, r, "", time.Time{}, io.NewSectionReader(reader, 0, g.asset.Bytes))
}

// Check the manifest even on an already-open response; reassignment,
// withdrawal and expiry cut off a slow reader, not only its next seek.
type assetWriter struct {
	http.ResponseWriter
	feed   *assetFeed
	asset  appassets.Asset
	stream *progressiveReader
}

func (w assetWriter) WriteHeader(code int) {
	if w.stream != nil && (code == http.StatusOK || code == http.StatusPartialContent) {
		// ServeContent has parsed and validated the requested range. Do
		// not promise any bytes if the CAS cannot reserve this object.
		if !w.stream.open(w.feed, w.asset) {
			w.Header().Del("Content-Length")
			w.Header().Del("Content-Range")
			w.Header().Del("X-Cuelight-Streaming")
			w.ResponseWriter.WriteHeader(http.StatusNotFound)
			return
		}
		w.ResponseWriter.WriteHeader(code)
		// A seek may wait behind the upstream prefix. Let Electron receive
		// the status and signed size before its response-header deadline.
		_ = http.NewResponseController(w.ResponseWriter).Flush()
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w assetWriter) Write(p []byte) (int, error) {
	w.feed.mu.Lock()
	ok := w.feed.allowedLocked(w.asset)
	if ok && w.feed.current.Manifest.V == 2 {
		// Decoders close and reopen ranges between seeks and loops. Keep
		// the last picture and audio bed pinned across those gaps, until
		// replaced or withdrawn. Active responses also hold CAS pins.
		if w.feed.playing == nil {
			w.feed.playing = make(map[string]string)
		}
		w.feed.playing[playbackKind(w.asset)] = w.asset.SHA256
	}
	w.feed.mu.Unlock()
	if !ok {
		return 0, io.ErrClosedPipe
	}
	n, err := w.ResponseWriter.Write(p)
	w.feed.bridge.served.Add(int64(n))
	return n, err
}
