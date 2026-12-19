package runtime

import (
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
	for _, a := range f.current.Manifest.Assets {
		if (!requireID || a.ID == asset.ID) && a.SHA256 == asset.SHA256 && a.MIME == asset.MIME && a.Bytes == asset.Bytes {
			return true
		}
	}
	return false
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
	for _, a := range f.current.Manifest.Assets {
		if a.ID != id || a.SHA256 != digest {
			continue
		}
		if !playback {
			_, release, ok := f.openLocked(a)
			if !ok {
				return ""
			}
			release()
		}
		// A warm-only handle may never gain access to provisional data.
		// At most one live path per asset and mode.
		now := f.clock.Now()
		path := ""
		for p, g := range f.grants {
			if !now.Before(g.expires) {
				delete(f.grants, p)
			} else if g.asset.ID == id && g.playback == playback {
				path = p
			}
		}
		if path == "" {
			path = "/content/" + opaqueToken()
		}
		f.grants[path] = assetGrant{a, now.Add(5 * time.Minute), playback}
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

func (f *assetFeed) serveContent(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	g, ok := f.grants[r.URL.Path]
	if !ok || !f.clock.Now().Before(g.expires) || !f.allowedLocked(g.asset) {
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
	w.feed.mu.Unlock()
	if !ok {
		return 0, io.ErrClosedPipe
	}
	n, err := w.ResponseWriter.Write(p)
	w.feed.bridge.served.Add(int64(n))
	return n, err
}
