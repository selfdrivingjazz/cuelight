package localcas

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Older players already clean .tmp. Completed speculative objects have a
// zero-byte marker here, so pruning the CAS path always releases their data.
const prefetchPrefix = "prefetch-"
const seekPrefix = "seek-"

func (s *Store) seekPath(digest string) string {
	return filepath.Join(s.root, ".tmp", seekPrefix+digest)
}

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

// ResumePut rehashes the saved prefix, then lets one writer fill missing
// ranges. Only a complete, verified object can acquire the canonical name.
func (s *Store) ResumePut(ctx context.Context, plan CachePlan, admitted chan<- struct{}, fill func(io.WriterAt, int64) error) (Object, error) {
	digest, size := plan.Prefetch, plan.Required
	file, err := s.reserve(plan)
	if err != nil {
		return Object{}, err
	}
	w := &rangeFile{store: s, file: file, digest: digest, size: size, hash: sha256.New()}
	committing := false
	defer func() {
		file.Close()
		if !committing {
			s.cacheMu.Lock()
		}
		if w.sparse {
			// A cancelled seek can retain only the contiguous prefix.
			if path := s.seekPath(digest); os.Truncate(path, w.prefix) == nil {
				_ = os.Rename(path, file.Name())
			}
		}
		delete(s.pending, digest)
		s.cacheMu.Unlock()
	}()
	if admitted != nil {
		close(admitted)
	}
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer stop()
	w.prefix, err = io.Copy(w.hash, io.LimitReader(file, size+1))
	if err != nil {
		return Object{}, err
	}
	if w.prefix > size {
		_ = os.Remove(file.Name())
		return Object{}, errors.New("prefetch partial exceeds declared size")
	}
	if w.prefix < size {
		if err := fill(w, w.prefix); err != nil {
			return Object{}, err
		}
	}
	// In-order transfers hash as they arrive. Only the out-of-order
	// suffix needs a disk pass, after the gaps preceding it are filled.
	if w.prefix < size {
		if _, err := io.CopyN(w.hash, io.NewSectionReader(file, w.prefix, size-w.prefix), size-w.prefix); err != nil {
			return Object{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Object{}, err
	}
	s.cacheMu.Lock()
	committing = true
	if w.sparse {
		if err := os.Rename(s.seekPath(digest), file.Name()); err != nil {
			return Object{}, err
		}
		w.sparse = false
	}
	obj, err := s.commit(file, size, hex.EncodeToString(w.hash.Sum(nil)), digest)
	if err != nil {
		_ = os.Remove(file.Name())
		return Object{}, err
	}
	return obj, s.markPrefetch(digest)
}

type rangeFile struct {
	store        *Store
	file         *os.File
	digest       string
	size, prefix int64
	hash         hash.Hash
	sparse       bool
}

func (w *rangeFile) WriteAt(p []byte, off int64) (int, error) {
	if off < w.prefix || off > w.size-int64(len(p)) {
		return 0, errors.New("invalid prefetch write range")
	}
	if off != w.prefix && !w.sparse {
		// Change names durably *before* making a hole. A killed player
		// (or a downgrade) must not mistake sparse length for usable data.
		w.store.cacheMu.Lock()
		err := os.Rename(w.file.Name(), w.store.seekPath(w.digest))
		w.store.cacheMu.Unlock()
		if err != nil {
			return 0, err
		}
		w.sparse = true
		if err := syncDirectory(filepath.Dir(w.file.Name())); err != nil {
			return 0, err
		}
	}
	n, err := w.file.WriteAt(p, off)
	if off == w.prefix {
		w.hash.Write(p[:n])
		w.prefix += int64(n)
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
	if errors.Is(err, os.ErrNotExist) {
		f, err = os.Open(s.seekPath(digest))
	}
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
