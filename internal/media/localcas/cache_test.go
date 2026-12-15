package localcas

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrepareCacheEvictsOnlyWhatNextBatchNeeds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		limit, available int64
	}{
		{"budget", 16, 100},
		{"disk", 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1000, 0)
			put := func(data string, age time.Duration) Object {
				t.Helper()
				obj, err := s.Put(strings.NewReader(data), "")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(obj.Path, now, now.Add(-age)); err != nil {
					t.Fatal(err)
				}
				return obj
			}
			active := put("live", 4*time.Hour)
			next := put("next", 3*time.Hour)
			old := put("gone", 2*time.Hour)
			recent := put("keep", time.Hour)
			plan := CachePlan{MaxBytes: tc.limit, Available: tc.available, Required: 4, Now: now,
				Pinned: map[string]bool{active.Digest: true, next.Digest: true}}
			if err := s.PrepareCache(plan); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Stat(old.Digest); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("old victim: %v", err)
			}
			for _, o := range []Object{active, next, recent} {
				if _, err := s.Stat(o.Digest); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPrepareCacheCountsRecentPartialsAndRejectsImpossibleBatch(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	active, err := s.Put(strings.NewReader("live"), "")
	if err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(root, ".tmp", "upload-crash.partial")
	if err := os.WriteFile(partial, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := CachePlan{Pinned: map[string]bool{active.Digest: true}, Required: 4, MaxBytes: 8, Available: 100, Now: time.Now(), PartialGrace: time.Hour}
	if err := s.PrepareCache(plan); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("overcommit: %v", err)
	}
	plan.Now = plan.Now.Add(2 * time.Hour)
	if err := s.PrepareCache(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partial); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired partial: %v", err)
	}
	if _, err := s.Stat(active.Digest); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareCacheCannotDeleteInFlightPartial(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer w.Close()
	done := make(chan error, 1)
	go func() {
		_, err := s.Put(r, "")
		r.CloseWithError(err)
		done <- err
	}()
	if _, err := w.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := s.PrepareCache(CachePlan{MaxBytes: 1, Now: time.Now().Add(time.Hour)}); err == nil {
		t.Fatal("pruned during live download")
	}
	w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
