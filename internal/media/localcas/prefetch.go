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

// Older players already clean .tmp. Completed speculative objects have a
// zero-byte marker here, so pruning the CAS path always releases their data.
const prefetchPrefix = "prefetch-"

func (s *Store) prefetchPath(digest string) string {
	return filepath.Join(s.root, ".tmp", prefetchPrefix+digest)
}

func (s *Store) markPrefetch(digest string) error {
	path := s.prefetchPath(digest)
	// commit uses link(2). Never truncate the temporary name in place.
	if err := os.Remove(path); err != nil {
		return err
	}
	marker, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return marker.Close()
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
	return obj, s.markPrefetch(digest)
}

// DiscardCorrupt unlinks only the exact object that failed verification.
// The player supplies current candidate pins; the store owns reader pins
// and excludes writes and eviction for the whole identity check.
func (s *Store) DiscardCorrupt(digest string, observed os.FileInfo, pins map[string]bool) error {
	path, err := s.path(digest)
	if err != nil {
		return err
	}
	if pins[digest] || !s.writes.TryLock() {
		return errors.New("cache object is in use")
	}
	defer s.writes.Unlock()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.readers[digest] != 0 {
		return errors.New("cache object has active readers")
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !current.Mode().IsRegular() || !os.SameFile(observed, current) || current.Size() != observed.Size() || !current.ModTime().Equal(observed.ModTime()) {
		return errors.New("cache object changed during verification")
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	delete(s.usedAt, digest)
	if err := os.Remove(s.prefetchPath(digest)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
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
