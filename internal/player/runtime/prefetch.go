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
		f.mu.Lock()
		if !f.allowedLocked(a) {
			f.mu.Unlock()
			return context.Canceled
		}
		flight := f.flights[a.SHA256]
		if flight == nil {
			// The next poll resumes the speculative queue. Do not contend
			// with a different in-flight picture or audio stream.
			if len(f.flights) > 0 {
				f.mu.Unlock()
				return nil
			}
			flight = f.startFlightLocked(a, priorities)
		}
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			f.mu.Lock()
			if flight.readers == 0 {
				flight.cancel()
			}
			f.mu.Unlock()
			return ctx.Err()
		case <-flight.done:
			if accessDenied(flight.err) || errors.Is(flight.err, context.Canceled) {
				return flight.err
			}
		}
	}
	return nil
}

func (f *assetFeed) download(ctx context.Context, flight *assetFlight, priorities map[string]int) error {
	a := flight.asset
	if err := f.checkCached(ctx, a); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	limit := min(int64(appassets.MaxPrefetchBytes), f.config.CacheMaxBytes/4)
	if a.Bytes > limit {
		return localcas.ErrCacheFull
	}
	free, err := f.capacity.AvailableBytes(ctx)
	if err != nil || free < prefetchReserve+a.Bytes {
		return localcas.ErrCacheFull
	}
	f.mu.Lock()
	if ctx.Err() != nil || !f.allowedLocked(a) {
		f.mu.Unlock()
		return context.Canceled
	}
	pins := f.pins
	if priorities == nil {
		priorities = make(map[string]int, len(f.current.Manifest.Assets))
		for _, other := range f.current.Manifest.Assets {
			if rank, ok := priorities[other.SHA256]; !ok || other.Priority < rank {
				priorities[other.SHA256] = other.Priority
			}
		}
		// Playback outranks every speculative file, never normal playback
		// objects, pins or other active transfers.
		priorities[a.SHA256] = -1
	}
	f.mu.Unlock()
	plan := localcas.CachePlan{
		MaxBytes: f.config.CacheMaxBytes, Available: free - prefetchReserve, Required: a.Bytes,
		PartialGrace: f.config.PartialGrace, Now: f.clock.Now(), Pinned: pins,
		Prefetch: a.SHA256, PrefetchLimit: limit, Priorities: priorities,
	}
	obj, err := f.cache.ResumePut(ctx, plan, func(offset int64) (io.ReadCloser, error) {
		return f.fetch(ctx, a, offset)
	}, flight.progress)
	if err != nil {
		return err
	}
	info, err := os.Stat(obj.Path)
	if err != nil {
		return err
	}
	if info.Size() != a.Bytes {
		return ErrReleaseBinding
	}
	f.remember(ctx, a.SHA256, info)
	return nil
}

func (f *assetFeed) remember(ctx context.Context, digest string, info os.FileInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() != nil || !f.validLocked() || !containsDigest(f.current.Manifest.Assets, digest) {
		return
	}
	// File identity is not authority. Reuse verification across scope
	// changes so returning to a large file does not rehash it before play.
	// Lookup still requires a current signed entry and an unchanged file.
	if len(f.verified) >= appassets.MaxAssets && f.verified[digest] == nil {
		for old := range f.verified {
			if !containsDigest(f.current.Manifest.Assets, old) {
				delete(f.verified, old)
				break
			}
		}
	}
	f.verified[digest] = info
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
	f.bridge.fetches.Add(1)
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
