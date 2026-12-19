package localcas

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func contentDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func specPlan(data string) CachePlan {
	digest := contentDigest(data)
	return CachePlan{MaxBytes: 1024, Available: 1024, PrefetchLimit: 1024, Required: int64(len(data)), Prefetch: digest,
		Priorities: map[string]int{digest: 0}, PartialGrace: time.Hour, Now: time.Now()}
}

func writeSpec(t *testing.T, s *Store, data string) Object {
	t.Helper()
	obj, err := s.ResumePut(t.Context(), specPlan(data), nil, func(w io.WriterAt, offset int64) error {
		_, err := w.WriteAt([]byte(data[offset:]), offset)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestPrefetchDowngradeReclaimsCanonicalObject(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj := writeSpec(t, s, "payload")
	// The previous player knows only the canonical path. Removing it
	// must not leave a second copy (or a hard link) consuming its budget.
	if err := os.Remove(obj.Path); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(s.prefetchPath(obj.Digest)); err != nil || info.Size() != 0 {
		t.Fatalf("downgrade retained data: %v %v", info, err)
	}
	if err := s.PrepareCache(CachePlan{MaxBytes: 7, Required: 7, Available: 7, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.prefetchPath(obj.Digest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned marker left behind: %v", err)
	}
}

func TestResumePutSurvivesRestartAndRehashesPrefix(t *testing.T) {
	for _, prefix := range []string{"ab", "XX"} {
		t.Run(prefix, func(t *testing.T) {
			root := t.TempDir()
			s, err := New(root)
			if err != nil {
				t.Fatal(err)
			}
			digest := contentDigest("abcd")
			_, err = s.ResumePut(t.Context(), specPlan("abcd"), nil, func(w io.WriterAt, offset int64) error {
				_, err := w.WriteAt([]byte(prefix), offset)
				return err
			})
			if err == nil {
				t.Fatal("accepted truncated object")
			}
			if _, err := s.Stat(digest); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial published: %v", err)
			}
			s, err = New(root)
			if err != nil {
				t.Fatal(err)
			}
			plan := CachePlan{Required: 4, MaxBytes: 4, Available: 2, Prefetch: digest, PrefetchLimit: 4, Priorities: map[string]int{digest: 0}, PartialGrace: time.Hour, Now: time.Now()}
			_, err = s.ResumePut(t.Context(), plan, nil, func(w io.WriterAt, offset int64) error {
				if offset != 2 {
					t.Fatalf("resume offset %d", offset)
				}
				_, err := w.WriteAt([]byte("cd"), offset)
				return err
			})
			if prefix == "XX" {
				if err == nil {
					t.Fatal("corrupt prefix accepted")
				}
				if _, err := s.Stat(digest); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("tampered object published: %v", err)
				}
				writeSpec(t, s, "abcd")
			} else if err != nil {
				t.Fatal(err)
			}
			f, err := s.Open(digest)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if data, err := io.ReadAll(f); err != nil || string(data) != "abcd" {
				t.Fatalf("cached bytes: %q %v", data, err)
			}
		})
	}
}

func TestPrefetchAdmissionChargesProgressAfterFreeSpaceSample(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ResumePut(t.Context(), specPlan("abcd"), nil, func(w io.WriterAt, _ int64) error {
		other := specPlan("next")
		other.AvailableNow = func() (int64, error) {
			// The first writer advances after free space is observed but
			// before the size of the growing file is measured.
			_, err := w.WriteAt([]byte("abc"), 0)
			return 7, err
		}
		if err := s.PrepareCache(other); !errors.Is(err, ErrCacheFull) {
			t.Fatalf("overcommitted concurrent writer: %v", err)
		}
		_, err := w.WriteAt([]byte("d"), 3)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestResumePutDropsHolesAfterInterruptedSeek(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "restart"}[crash], func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			plan := specPlan("abcdefgh")
			if crash {
				// A killed writer left a sparse file with a plausible size.
				file, err := os.Create(s.seekPath(plan.Prefetch))
				if err != nil {
					t.Fatal(err)
				}
				_, err = file.WriteAt([]byte("gh"), 6)
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, err = s.ResumePut(t.Context(), plan, nil, func(w io.WriterAt, _ int64) error {
					if _, err := w.WriteAt([]byte("ab"), 0); err != nil {
						return err
					}
					if _, err := w.WriteAt([]byte("gh"), 6); err != nil {
						return err
					}
					return io.ErrUnexpectedEOF
				})
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatal(err)
				}
			}
			_, err = s.ResumePut(t.Context(), plan, nil, func(w io.WriterAt, prefix int64) error {
				if (crash && prefix != 0) || (!crash && prefix != 2) {
					t.Fatalf("resumed from %d", prefix)
				}
				_, err := w.WriteAt([]byte("abcdefgh"[prefix:]), prefix)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(s.seekPath(plan.Prefetch)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale seek data: %v", err)
			}
		})
	}
}
func TestPrefetchEvictsStaleThenLowestPriorityLRU(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := s.Put(strings.NewReader("base"), "")
	if err != nil {
		t.Fatal(err)
	}
	high := writeSpec(t, s, "high")
	warm := writeSpec(t, s, "warm")
	cold := writeSpec(t, s, "cold")
	stale := writeSpec(t, s, "gone")
	// Reconstruct ownership from disk; no in-memory eviction history.
	s, err = New(root)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(cold.Path, past, past); err != nil {
		t.Fatal(err)
	}
	_, release, err := s.OpenPinned(warm.Digest)
	if err != nil {
		t.Fatal(err)
	}
	release()
	_, unpin, err := s.OpenPinned(stale.Digest)
	if err != nil {
		t.Fatal(err)
	}
	newDigest := contentDigest("next")
	plan := CachePlan{MaxBytes: 100, Available: 100, Required: 4, PrefetchLimit: 16, Prefetch: newDigest,
		Priorities: map[string]int{high.Digest: 1, warm.Digest: 9, cold.Digest: 9, newDigest: 0}}
	if err := s.PrepareCache(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(cold.Digest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cold kept: %v", err)
	}
	for _, keep := range []Object{stale, warm, high, ordinary} {
		if _, err := s.Stat(keep.Digest); err != nil {
			t.Fatal(err)
		}
	}
	unpin()
	plan.PrefetchLimit = 12
	if err := s.PrepareCache(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(stale.Digest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale kept: %v", err)
	}
	plan.PrefetchLimit = 8
	plan.Priorities[newDigest] = 10
	if err := s.PrepareCache(plan); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("lower priority displaced higher: %v", err)
	}
	plan.Priorities[newDigest] = 0
	if err := s.PrepareCache(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(warm.Digest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lower priority kept: %v", err)
	}
	plan.MaxBytes = 8
	plan.Pinned = map[string]bool{high.Digest: true}
	if err := s.PrepareCache(plan); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("evicted required file: %v", err)
	}
	for _, keep := range []Object{high, ordinary} {
		if _, err := s.Stat(keep.Digest); err != nil {
			t.Fatal(err)
		}
	}
}
