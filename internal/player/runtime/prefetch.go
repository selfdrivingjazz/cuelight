package runtime

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

// Leave headroom for the journal, the desktop profile and required writes.
const prefetchReserve = 64 << 20

func (f *assetFeed) prefetch(ctx context.Context, m appassets.Manifest) error {
	limit := min(int64(appassets.MaxPrefetchBytes), f.config.CacheMaxBytes/4)
	assets := slices.Clone(m.Assets)
	slices.SortStableFunc(assets, func(a, b appassets.Asset) int { return cmp.Compare(a.Priority, b.Priority) })
	priorities := make(map[string]int, len(assets))
	unique := assets[:0]
	for _, a := range assets {
		if _, seen := priorities[a.SHA256]; !seen {
			priorities[a.SHA256] = a.Priority
			unique = append(unique, a)
		}
	}
	for _, a := range unique {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := f.checkCached(ctx, a); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if a.Bytes > limit {
			continue
		}
		free, err := f.capacity.AvailableBytes(ctx)
		if err != nil || free < prefetchReserve+a.Bytes {
			continue
		}
		f.mu.Lock()
		pins := f.pins
		f.mu.Unlock()
		plan := localcas.CachePlan{
			MaxBytes: f.config.CacheMaxBytes, Available: free - prefetchReserve, Required: a.Bytes,
			PartialGrace: f.config.PartialGrace, Now: f.clock.Now(), Pinned: pins,
			Prefetch: a.SHA256, PrefetchLimit: limit, Priorities: priorities,
		}
		if err := f.cache.PrepareCache(plan); err != nil {
			continue
		}
		obj, err := f.cache.ResumePut(ctx, a.SHA256, a.Bytes, func(offset int64) (io.ReadCloser, error) {
			return f.fetch(ctx, a, offset)
		})
		if accessDenied(err) {
			return err
		}
		if err == nil {
			if info, err := os.Stat(obj.Path); err == nil && info.Size() == a.Bytes {
				f.remember(ctx, a.SHA256, info)
			}
		}
	}
	return nil
}

func (f *assetFeed) remember(ctx context.Context, digest string, info os.FileInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() == nil && f.validLocked() && containsDigest(f.current.Manifest.Assets, digest) {
		f.verified[digest] = info
	}
}

func sameObject(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Mode().IsRegular() && b.Mode().IsRegular() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

// Verify disk hits once per process/file identity, not on every range. Do
// not expose the path during hashing, or accept a post-verification rewrite.
func (f *assetFeed) checkCached(ctx context.Context, a appassets.Asset) error {
	file, err := f.cache.Open(a.SHA256)
	if err != nil {
		return err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return ErrReleaseBinding
	}
	f.mu.Lock()
	known := sameObject(before, f.verified[a.SHA256]) && before.Size() == a.Bytes
	if !known {
		delete(f.verified, a.SHA256)
	}
	f.mu.Unlock()
	if known {
		return nil
	}
	if before.Size() != a.Bytes {
		return f.discard(a.SHA256, before)
	}
	h := sha256.New()
	if _, err := io.Copy(h, cancellableReader{ctx, file}); err != nil {
		return err
	}
	after, err := file.Stat()
	if err != nil || !sameObject(before, after) {
		return ErrReleaseBinding
	}
	if hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return f.discard(a.SHA256, after)
	}
	f.remember(ctx, a.SHA256, after)
	return nil
}

func (f *assetFeed) discard(digest string, observed os.FileInfo) error {
	f.mu.Lock()
	pins := f.pins
	f.mu.Unlock()
	if err := f.cache.DiscardCorrupt(digest, observed, pins); err != nil {
		return err
	}
	// Re-enter normal admission, including pressure and priority checks.
	return os.ErrNotExist
}

type cancellableReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (f *assetFeed) fetch(ctx context.Context, a appassets.Asset, offset int64) (io.ReadCloser, error) {
	meta, err := f.source.HeadArtifact(ctx, a.SHA256)
	if err != nil {
		return nil, err
	}
	if meta.Size != a.Bytes || meta.ETag == "" {
		return nil, ErrReleaseBinding
	}
	var requested *client.ByteRange
	if offset != 0 {
		requested = &client.ByteRange{Start: offset}
	}
	body, err := f.source.GetArtifact(ctx, a.SHA256, requested, meta.ETag)
	if err != nil {
		return nil, err
	}
	if body.Partial != (offset != 0) || body.Size != a.Bytes-offset || body.ETag != meta.ETag ||
		offset != 0 && body.ContentRange != fmt.Sprintf("bytes %d-%d/%d", offset, a.Bytes-1, a.Bytes) {
		_ = body.Body.Close()
		return nil, ErrReleaseBinding
	}
	return &downloadCounter{body.Body, f.bridge}, nil
}

type downloadCounter struct {
	io.ReadCloser
	bridge *assetBridge
}

func (c *downloadCounter) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.bridge.fetched.Add(int64(n))
	return n, err
}
