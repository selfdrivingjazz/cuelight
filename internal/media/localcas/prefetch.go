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

// reserve atomically admits and protects the growing prefix. Other media
// (e.g. a simultaneous audio bed) can start without waiting for this download.
func (s *Store) reserve(plan CachePlan) (*os.File, error) {
	s.writes.Lock()
	defer s.writes.Unlock()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	digest := plan.Prefetch
	if plan.Required <= 0 || ValidateDigest(digest) != nil || s.pending[digest] != 0 {
		return nil, errors.New("invalid or duplicate prefetch")
	}
	if _, err := s.Stat(digest); err == nil {
		return nil, os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := s.prepareLocked(plan); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(s.prefetchPath(digest), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if s.pending == nil {
		s.pending = make(map[string]int64)
	}
	s.pending[digest] = plan.Required
	return file, nil
}

// ResumePut rehashes the saved prefix before requesting the missing range.
// Progress reports the readable prefix, never proof of a valid digest.
// A short response is resumable, but a corrupt complete object is not.
func (s *Store) ResumePut(ctx context.Context, plan CachePlan, fetch func(offset int64) (io.ReadCloser, error), progress func(int64)) (Object, error) {
	digest, size := plan.Prefetch, plan.Required
	file, err := s.reserve(plan)
	if err != nil {
		return Object{}, err
	}
	committing := false
	defer func() {
		file.Close()
		if !committing {
			s.cacheMu.Lock()
		}
		delete(s.pending, digest)
		s.cacheMu.Unlock()
	}()
	path := file.Name()
	if progress != nil {
		progress(0)
	}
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
		if progress != nil && offset > 0 {
			progress(offset)
		}
		body, err := fetch(offset)
		if err != nil {
			return Object{}, err
		}
		defer body.Close()
		writer := io.MultiWriter(file, hash)
		if progress != nil {
			writer = &prefixWriter{writer, offset, progress}
		}
		if _, err := io.CopyN(writer, body, size-offset); err != nil {
			return Object{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Object{}, err
	}
	// Publish the canonical name, replace the prefix with its marker and
	// remove the reservation under the same lock as OpenPartialPinned.
	s.cacheMu.Lock()
	committing = true
	obj, err := s.commit(file, size, hex.EncodeToString(hash.Sum(nil)), digest)
	if err != nil {
		_ = os.Remove(path)
		return Object{}, err
	}
	return obj, s.markPrefetch(digest)
}

type prefixWriter struct {
	dst      io.Writer
	offset   int64
	progress func(int64)
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 {
		w.offset += int64(n)
		w.progress(w.offset)
	}
	return n, err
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
	return f, s.pinLocked(digest, f), nil
}

// OpenPartialPinned is only for progressive playback. Never return a marker,
// abandoned prefix or committed object through this interface.
func (s *Store) OpenPartialPinned(digest string) (*os.File, func(), error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.pending[digest] == 0 {
		return nil, nil, os.ErrNotExist
	}
	f, err := os.Open(s.prefetchPath(digest))
	if err != nil {
		return nil, nil, err
	}
	return f, s.pinLocked(digest, f), nil
}

func (s *Store) pinLocked(digest string, f *os.File) func() {
	if s.readers == nil {
		s.readers = make(map[string]int)
		s.usedAt = make(map[string]time.Time)
	}
	s.readers[digest]++
	s.usedAt[digest] = time.Now()
	return func() {
		_ = f.Close()
		s.cacheMu.Lock()
		defer s.cacheMu.Unlock()
		s.readers[digest]--
		if s.readers[digest] == 0 {
			delete(s.readers, digest)
		}
	}
}
