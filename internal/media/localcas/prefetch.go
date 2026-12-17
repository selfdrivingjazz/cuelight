package localcas

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// The player serializes admissions and writes. The presence of a file in
// .prefetch records speculative ownership across restarts. It is the partial
// until committed, then a second link to the same inode, not a second copy.
func (s *Store) prefetchPath(digest string) string {
	return filepath.Join(s.root, ".prefetch", digest)
}

// ResumePut rehashes the saved prefix before requesting the missing range.
// A short response is resumable, but a corrupt complete object is not.
func (s *Store) ResumePut(ctx context.Context, digest string, size int64, fetch func(offset int64) (io.ReadCloser, error)) (Object, error) {
	if err := ValidateDigest(digest); err != nil {
		return Object{}, err
	}
	if size <= 0 {
		return Object{}, errors.New("invalid prefetch size")
	}
	s.writes.RLock()
	defer s.writes.RUnlock()
	if obj, err := s.Stat(digest); !errors.Is(err, os.ErrNotExist) {
		return obj, err
	}
	path := s.prefetchPath(digest)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Object{}, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Object{}, err
	}
	defer file.Close()
	// A large saved prefix can take seconds to rehash on an SD card.
	// Assignment changes must not wait for it before required downloads.
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer stop()
	hash := sha256.New()
	offset, err := io.Copy(hash, io.LimitReader(file, size+1))
	if err != nil {
		return Object{}, err
	}
	if offset > size {
		_ = os.Remove(path)
		return Object{}, errors.New("prefetch partial exceeds declared size")
	}
	if offset < size {
		body, err := fetch(offset)
		if err != nil {
			return Object{}, err
		}
		defer body.Close()
		if _, err := io.CopyN(io.MultiWriter(file, hash), body, size-offset); err != nil {
			return Object{}, err
		}
	}
	obj, err := s.commit(file, size, hex.EncodeToString(hash.Sum(nil)), digest)
	if err != nil {
		_ = os.Remove(path)
		return Object{}, err
	}
	return obj, nil
}

// OpenPinned keeps an opened file out of every eviction pass until release.
// Readers hold no store lock while streaming, even on slow range requests.
func (s *Store) OpenPinned(digest string) (*os.File, func(), error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	f, err := s.Open(digest)
	if err != nil {
		return nil, nil, err
	}
	if s.readers == nil {
		s.readers = make(map[string]int)
		s.usedAt = make(map[string]time.Time)
	}
	s.readers[digest]++
	s.usedAt[digest] = time.Now()
	return f, func() {
		_ = f.Close()
		s.cacheMu.Lock()
		defer s.cacheMu.Unlock()
		s.readers[digest]--
		if s.readers[digest] == 0 {
			delete(s.readers, digest)
		}
	}, nil
}
