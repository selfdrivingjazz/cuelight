package runtime

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
)

// AppAssetsHandler serves the desktop main process over the existing
// loopback server. A path alone grants nothing. Never allow browser CORS.
func (r *Reconciler) AppAssetsHandler() http.Handler { return &r.assets }

type assetGrant struct {
	asset   appassets.Asset
	expires time.Time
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
	if r.Method == http.MethodPost && r.URL.Path == "/resolve" {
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
		path := f.resolve(key.ID, key.SHA256)
		if path == "" {
			b.misses.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b.hits.Add(1)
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
	if !f.validLocked() {
		return false
	}
	for _, a := range f.current.Manifest.Assets {
		if a.ID == asset.ID && a.SHA256 == asset.SHA256 && a.MIME == asset.MIME && a.Bytes == asset.Bytes {
			return true
		}
	}
	return false
}

func (f *assetFeed) resolve(id, digest string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.validLocked() || f.verified[digest] == nil {
		return ""
	}
	for _, a := range f.current.Manifest.Assets {
		if a.ID != id || a.SHA256 != digest {
			continue
		}
		_, release, ok := f.openLocked(a)
		if !ok {
			return ""
		}
		release()
		// At most one live path per listed asset. Never resurrect an
		// expired path, even if the same immutable bytes are still cached.
		now := f.clock.Now()
		path := ""
		for p, g := range f.grants {
			if !now.Before(g.expires) {
				delete(f.grants, p)
			} else if g.asset.ID == id {
				path = p
			}
		}
		if path == "" {
			path = "/content/" + opaqueToken()
		}
		f.grants[path] = assetGrant{a, now.Add(5 * time.Minute)}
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
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer release()
	w.Header().Set("Content-Type", g.asset.MIME)
	w.Header().Set("ETag", `"`+g.asset.SHA256+`"`)
	http.ServeContent(assetWriter{w, f, g.asset}, r, "", time.Time{}, file)
}

// Check the manifest even on an already-open response; reassignment,
// withdrawal and expiry cut off a slow reader, not only its next seek.
type assetWriter struct {
	http.ResponseWriter
	feed  *assetFeed
	asset appassets.Asset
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
