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
	"strconv"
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
	// commit uses link(2). Replace its temporary name atomically; never
	// truncate the canonical object or leave a gap in marker ownership.
	marker, err := os.CreateTemp(filepath.Dir(path), "marker-")
	if err != nil {
		return err
	}
	if err := marker.Close(); err != nil {
		_ = os.Remove(marker.Name())
		return err
	}
	if err := os.Rename(marker.Name(), path); err != nil {
		_ = os.Remove(marker.Name())
		return err
	}
	return nil
}

var ErrDamagedResume = errors.New("saved cache bytes failed verification")

// A Reservation owns the file exclusively until Resume returns. If the
// caller abandons the download before Resume, it must call Release instead.
type Reservation struct {
	writer rangeFile
}

// Reserve atomically admits and protects a growing file. The caller can hold
// playback pins stable for this metadata-only step, not the hash or transfer.
func (s *Store) Reserve(plan CachePlan) (*Reservation, error) {
	s.writes.Lock()
	defer s.writes.Unlock()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	digest := plan.Prefetch
	if plan.Required <= 0 || ValidateDigest(digest) != nil || s.pending[digest] != nil {
		return nil, errors.New("invalid or duplicate prefetch")
	}
	if _, err := s.Stat(digest); err == nil {
		return nil, os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if plan.DiscardPartial && s.readers[digest] > 0 {
		return nil, ErrCacheFull
	}
	p := &reservation{size: plan.Required, headroom: plan.DiskHeadroom, recoverPrefix: -1}
	if err := s.prepareLocked(plan, nil, false, p); err != nil {
		return nil, err
	}
	path := s.prefetchPath(digest)
	var file *os.File
	var err error
	if p.seek != "" {
		file, err = os.OpenFile(p.seek, os.O_RDWR, 0)
	} else {
		file, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if info.Size() > plan.Required {
		file.Close()
		_ = os.Remove(file.Name())
		return nil, errors.New("prefetch partial exceeds declared size")
	}
	if s.pending == nil {
		s.pending = make(map[string]*reservation)
	}
	p.written.Store(info.Size())
	p.recovering = info.Size() > 0
	s.pending[digest] = p
	return &Reservation{writer: rangeFile{store: s, file: file, path: path, digest: digest, size: plan.Required, pending: p, plan: plan}}, nil
}

// Recovered reports whether this admission found saved bytes. Even an
// apparent full length can contain holes, so it is not a joinable hit.
func (r *Reservation) Recovered() bool { return r.writer.pending.recovering }

func (r *Reservation) Release() {
	w := &r.writer
	_ = w.file.Close()
	w.store.cacheMu.Lock()
	defer w.store.cacheMu.Unlock()
	if w.store.pending[w.digest] != w.pending {
		return
	}
	delete(w.store.pending, w.digest)
	if w.pending.written.Load() == 0 {
		_ = os.Remove(w.file.Name())
	}
}

// ResumePut rehashes the saved prefix, then lets one writer fill missing
// ranges. Only a complete, verified object can acquire the canonical name.
func (s *Store) ResumePut(ctx context.Context, plan CachePlan, admitted chan<- struct{}, fill func(io.WriterAt, int64) error) (Object, error) {
	res, err := s.Reserve(plan)
	if err != nil {
		return Object{}, err
	}
	return res.Resume(ctx, admitted, fill)
}

// Resume never publishes a recovered extent to a progressive reader.
// The decoder can join a new transfer immediately; a resumed transfer must
// first prove the complete digest, including any bytes after a power loss.
func (r *Reservation) Resume(ctx context.Context, admitted chan<- struct{}, fill func(io.WriterAt, int64) error) (Object, error) {
	w := &r.writer
	s, file, p, digest := w.store, w.file, w.pending, w.digest
	w.hash = sha256.New()
	committing := false
	defer func() {
		file.Close()
		if !committing {
			s.cacheMu.Lock()
		}
		if p.seek != "" && p.recoverPrefix < 0 {
			if os.Truncate(p.seek, w.prefix) == nil {
				_ = os.Rename(p.seek, w.path)
			}
		}
		delete(s.pending, digest)
		s.cacheMu.Unlock()
	}()
	recovered := r.Recovered()
	if admitted != nil && !recovered {
		close(admitted)
	}
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer stop()
	if err := w.hashPrefix(); err != nil {
		return Object{}, err
	}
	if w.prefix == w.size && p.recoverPrefix >= 0 && !w.matches() {
		// A plausible sparse EOF did not prove completeness. Keep at
		// most the prefix recorded before the first seek, still private.
		recovered = p.recoverPrefix > 0
		if err := w.reset(p.recoverPrefix); err != nil {
			return Object{}, err
		}
	}
	for {
		if w.prefix < w.size {
			if err := fill(w, w.prefix); err != nil {
				return Object{}, err
			}
		}
		if p.written.Load() != w.size {
			return Object{}, io.ErrUnexpectedEOF
		}
		// In-order transfers hash on arrival. Only the out-of-order
		// suffix needs a disk pass after the gaps are filled.
		if w.prefix < w.size {
			if _, err := w.hashRange(w.prefix, w.size-w.prefix); err != nil {
				return Object{}, err
			}
		}
		if err := ctx.Err(); err != nil {
			return Object{}, err
		}
		if w.matches() {
			break
		}
		if recovered && w.plan.Managed && w.plan.RequiredFiles[digest] == 0 {
			if err := w.reset(0); err != nil {
				return Object{}, err
			}
			recovered = false
			continue
		}
		s.cacheMu.Lock()
		committing = true
		_ = file.Close()
		path := w.path
		if p.seek != "" {
			path, p.seek = p.seek, ""
		}
		if err := os.Remove(path); err != nil {
			return Object{}, err
		}
		if recovered {
			return Object{}, ErrDamagedResume
		}
		return Object{}, errors.New("cache digest mismatch")
	}
	s.cacheMu.Lock()
	committing = true
	if p.seek != "" {
		if err := os.Rename(p.seek, w.path); err != nil {
			return Object{}, err
		}
		p.seek = ""
	}
	if err := w.checkSpaceLocked(); err != nil {
		return Object{}, err
	}
	obj, err := s.commit(file, w.path, w.size, digest, digest)
	if err != nil {
		return Object{}, err
	}
	if w.plan.RequiredFiles[digest] != 0 {
		return obj, os.Remove(w.path)
	}
	return obj, s.markPrefetch(digest)
}

func (w *rangeFile) matches() bool {
	return hex.EncodeToString(w.hash.Sum(nil)) == w.digest
}

type hashProgress struct {
	io.Writer
	progress func(int64)
}

func (h hashProgress) Write(p []byte) (int, error) {
	n, err := h.Writer.Write(p)
	if n > 0 {
		h.progress(int64(n))
	}
	return n, err
}

func (w *rangeFile) hashRange(start, length int64) (int64, error) {
	if length == 0 {
		return 0, nil
	}
	var dst io.Writer = w.hash
	if w.plan.Progress != nil {
		dst = hashProgress{dst, w.plan.Progress}
	}
	return io.CopyN(dst, io.NewSectionReader(w.file, start, length), length)
}

func (w *rangeFile) hashPrefix() error {
	var err error
	w.prefix, err = w.hashRange(0, w.pending.written.Load())
	return err
}

// Discarding bad bytes increases the outstanding reservation. Check actual
// free space again before issuing the replacement request.
func (w *rangeFile) reset(prefix int64) error {
	w.store.cacheMu.Lock()
	err := w.file.Truncate(prefix)
	if err == nil {
		w.prefix = prefix
		w.pending.written.Store(prefix)
		if w.pending.seek != "" {
			err = os.Rename(w.pending.seek, w.path)
			if err == nil {
				w.pending.seek, w.pending.recoverPrefix = "", -1
			}
		}
	}
	if err == nil {
		err = w.checkSpaceLocked()
	}
	w.store.cacheMu.Unlock()
	if err != nil {
		return err
	}
	w.hash.Reset()
	return w.hashPrefix()
}

type rangeFile struct {
	store        *Store
	file         *os.File
	path         string // ordinary prefix name, even while the inode has a seek name
	digest       string
	size, prefix int64
	hash         hash.Hash
	pending      *reservation
	plan         CachePlan
}

func (w *rangeFile) checkSpaceLocked() error {
	if w.plan.AvailableNow == nil {
		return nil
	}
	remaining := w.store.remainingLocked()
	free, err := w.plan.available()
	if err != nil {
		return err
	}
	if free < remaining {
		return ErrCacheFull
	}
	return nil
}

func (w *rangeFile) WriteAt(p []byte, off int64) (int, error) {
	if off < w.prefix || off > w.size-int64(len(p)) {
		return 0, errors.New("invalid prefetch write range")
	}
	if w.plan.AvailableNow != nil || off != w.prefix && w.pending.seek == "" {
		w.store.cacheMu.Lock()
		err := w.checkSpaceLocked()
		if err == nil && off != w.prefix && w.pending.seek == "" {
			// Persist the last known contiguous offset before making a
			// hole. On power loss never reuse sparse EOF as a prefix.
			path := w.store.seekPath(w.digest) + "-" + strconv.FormatInt(w.prefix, 10)
			if err = os.Rename(w.path, path); err == nil {
				w.pending.seek = path
				err = syncDirectory(filepath.Dir(path))
			}
		}
		w.store.cacheMu.Unlock()
		if err != nil {
			return 0, err
		}
	}
	n, err := w.file.WriteAt(p, off)
	w.pending.written.Add(int64(n))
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
	p := s.pending[digest]
	if p == nil || p.recovering {
		return nil, nil, os.ErrNotExist
	}
	path := p.seek
	if path == "" {
		path = s.prefetchPath(digest)
	}
	f, err := os.Open(path)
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
