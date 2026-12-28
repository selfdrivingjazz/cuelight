package localcas

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReservationAccountsForOnlyMissingRangesAcrossWriters(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	free := int64(112)
	plan := func(data string) CachePlan {
		p := specPlan(data)
		p.MaxBytes, p.MinFreeBytes = 12, 100
		p.AvailableNow = func() (int64, error) { return free, nil }
		return p
	}
	_, err = s.ResumePut(t.Context(), plan("abcdefgh"), nil, func(first io.WriterAt, _ int64) error {
		if _, err := first.WriteAt([]byte("ab"), 0); err != nil {
			return err
		}
		if _, err := first.WriteAt([]byte("gh"), 6); err != nil {
			return err
		}
		free -= 4
		_, err := s.ResumePut(t.Context(), plan("1234"), nil, func(second io.WriterAt, _ int64) error {
			if _, err := second.WriteAt([]byte("12"), 0); err != nil {
				return err
			}
			free -= 2
			status, err := s.MaintainCache(CachePlan{MaxBytes: 12, Available: free, MinFreeBytes: 100}, false)
			if err != nil || status.Used != 6 || status.Reserved != 6 || status.Protected != 6 {
				t.Fatalf("sparse reservation: %+v %v", status, err)
			}
			if err := s.PrepareCache(plan("!")); !errors.Is(err, ErrCacheFull) {
				t.Fatalf("overcommitted ceiling: %v", err)
			}
			free-- // A log consumed space in between chunks.
			if n, err := second.WriteAt([]byte("34"), 2); n != 0 || !errors.Is(err, ErrCacheFull) {
				t.Fatalf("crossed floor: %d %v", n, err)
			}
			return ErrCacheFull
		})
		if !errors.Is(err, ErrCacheFull) {
			t.Fatalf("second fill: %v", err)
		}
		_, err = first.WriteAt([]byte("cdef"), 2)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReservationDeclinedJoinKeepsRecoveryBoundary(t *testing.T) {
	for _, kind := range []string{"cold", "prefix", "seek", "complete"} {
		t.Run(kind, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p := specPlan("abcdefgh")
			p.Managed = true
			want := int64(2)
			switch kind {
			case "cold":
				want = 0
			case "prefix":
				err = os.WriteFile(s.prefetchPath(p.Prefetch), []byte("ab"), 0600)
			case "seek":
				err = os.WriteFile(s.seekPath(p.Prefetch)+"-2", []byte("ab\x00\x00\x00\x00gh"), 0600)
			case "complete":
				err = os.WriteFile(s.prefetchPath(p.Prefetch), []byte("abcdefgh"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.Reserve(p)
			if err != nil {
				t.Fatal(err)
			}
			if res.Recovered() != (kind != "cold") {
				t.Fatalf("wrong join decision for %s", kind)
			}
			res.Release()
			obj, err := s.ResumePut(t.Context(), p, nil, func(dst io.WriterAt, offset int64) error {
				if kind == "complete" || offset != want {
					t.Fatalf("lost saved bytes: requested offset %d", offset)
				}
				_, err := dst.WriteAt([]byte("abcdefgh"[offset:]), offset)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(obj.Path); err != nil || string(data) != "abcdefgh" {
				t.Fatalf("bad bytes after declined join: %q %v", data, err)
			}
		})
	}
}

func TestDiscardPartialStartsOneJoinableColdTransfer(t *testing.T) {
	for _, kind := range []string{"prefix", "unpromoted", "sparse", "short seek"} {
		t.Run(kind, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const data = "abcdefgh"
			p := specPlan(data)
			p.MaxBytes, p.DiscardPartial = p.Required, true
			path := s.prefetchPath(p.Prefetch)
			if kind == "sparse" || kind == "short seek" {
				path = s.seekPath(p.Prefetch) + "-2"
			}
			old, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer old.Close()
			prefix := "XX"
			if kind == "unpromoted" {
				prefix = data
			}
			if _, err := old.WriteString(prefix); err != nil {
				t.Fatal(err)
			}
			if kind == "sparse" || kind == "short seek" {
				offset := p.Required - 1
				if kind == "short seek" {
					offset--
				}
				if _, err := old.WriteAt([]byte("X"), offset); err != nil {
					t.Fatal(err)
				}
			}
			p.Progress = func(int64) { t.Fatal("foreground hashed stale disk bytes") }
			r, err := s.Reserve(p)
			if err != nil {
				t.Fatal(err)
			}
			if r.Recovered() {
				t.Fatal("new foreground transfer still waiting for recovery")
			}
			ch := make(chan struct{})
			calls := 0
			obj, err := r.Resume(t.Context(), ch, func(w io.WriterAt, off int64) error {
				calls++
				select {
				case <-ch:
				default:
					t.Fatal("cold transfer not joinable")
				}
				if off != 0 {
					t.Fatalf("started at stale offset %d", off)
				}
				if _, err := w.WriteAt([]byte("ab"), 0); err != nil {
					return err
				}
				f, release, err := s.OpenPartialPinned(p.Prefetch)
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(f)
				release()
				if err != nil || string(b) != "ab" {
					t.Fatalf("old bytes exposed: %q, %v", b, err)
				}
				_, err = w.WriteAt([]byte(data[2:]), 2)
				return err
			})
			if err != nil || calls != 1 {
				t.Fatalf("got %d transfers, %v", calls, err)
			}
			if _, err := s.Reserve(p); !errors.Is(err, os.ErrExist) {
				t.Fatalf("overwrote a promoted file: %v", err)
			}
			if b, err := os.ReadFile(obj.Path); err != nil || string(b) != data {
				t.Fatalf("lost verified file: %q, %v", b, err)
			}
		})
	}
}

func TestDiscardPartialReservesWholeFileAfterUnlink(t *testing.T) {
	for _, kind := range []string{"still allocated", "released", "space unknown"} {
		t.Run(kind, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			other, err := s.Reserve(specPlan("1234"))
			if err != nil {
				t.Fatal(err)
			}
			defer other.Release()
			p := specPlan("abcdefgh")
			p.MaxBytes, p.MinFreeBytes, p.DiskHeadroom, p.DiscardPartial = 12, 100, WriteHeadroom, true
			path := s.seekPath(p.Prefetch) + "-4"
			if err := os.WriteFile(path, []byte("abcd\x00\x00gh"), 0600); err != nil {
				t.Fatal(err)
			}
			p.AvailableNow = func() (int64, error) {
				free := p.MinFreeBytes + p.DiskHeadroom + 4 // existing reservation
				if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
					switch kind {
					case "released":
						return free + 8, nil
					case "space unknown":
						return 0, syscall.EIO
					}
				}
				return free + 4, nil // enough only for a resumed transfer
			}
			r, err := s.Reserve(p)
			if kind != "released" {
				want := ErrCacheFull
				if kind == "space unknown" {
					want = ErrSpaceUnknown
				}
				if !errors.Is(err, want) {
					t.Fatalf("counted discarded bytes toward disk floor: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Release()
			stats, err := s.MaintainCache(CachePlan{MaxBytes: 12, Available: WriteHeadroom + 12}, false)
			if err != nil || stats.Reserved != 12 || stats.Used != 0 {
				t.Fatalf("not fully reserved: %+v %v", stats, err)
			}
		})
	}
}

func TestDiscardPartialProtectsReaderAfterWriterStops(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := specPlan("abcd")
	var release func()
	_, err = s.ResumePut(t.Context(), p, nil, func(w io.WriterAt, off int64) error {
		if _, err := w.WriteAt([]byte("ab"), off); err != nil {
			return err
		}
		_, release, err = s.OpenPartialPinned(p.Prefetch)
		return err
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	p.DiscardPartial = true
	if _, err := s.Reserve(p); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("displaced active decoder: %v", err)
	}
	release()
	p.DiscardPartial = false
	r, err := s.Reserve(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Release()
	if !r.Recovered() {
		t.Fatal("lost the protected prefix")
	}
}

func TestReservationKeepsFilesystemHeadroomAcrossWriters(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, q := specPlan("abcd"), specPlan("more")
	const floor int64 = 2 << 30
	free := floor + 4
	for _, plan := range []*CachePlan{&p, &q} {
		plan.AvailableNow = func() (int64, error) { return free, nil }
		plan.MinFreeBytes, plan.DiskHeadroom = floor, WriteHeadroom
	}
	if _, err := s.Reserve(p); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("payload alone consumed all remaining space: %v", err)
	}
	free += WriteHeadroom
	first, err := s.Reserve(p)
	if err != nil {
		t.Fatal(err)
	}
	free += 4
	if _, err := s.Reserve(q); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("double-spent first writer's marker allowance: %v", err)
	}
	first.Release()
	free -= 4
	_, err = s.ResumePut(t.Context(), q, nil, func(dst io.WriterAt, off int64) error {
		_, err := dst.WriteAt([]byte("more"), off)
		free -= 5 // payload plus one byte stolen before shard/link creation
		return err
	})
	if !errors.Is(err, ErrCacheFull) {
		t.Fatalf("promoted despite no remaining metadata allowance: %v", err)
	}
	if _, err := s.Stat(q.Prefetch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published under pressure: %v", err)
	}
	free++
	var rehashed int64
	q.Progress = func(n int64) { rehashed += n }
	_, err = s.ResumePut(t.Context(), q, nil, func(io.WriterAt, int64) error {
		t.Fatal("refetched complete payload after metadata pressure")
		return nil
	})
	if err != nil || rehashed != 4 {
		t.Fatalf("resume progress: %d bytes %v", rehashed, err)
	}
}

func TestCacheENOSPCLeavesOnlyTheDurablePrefix(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip("requires /dev/full")
	}
	defer full.Close()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	p := specPlan("abcdefgh")
	_, err = s.ResumePut(t.Context(), p, nil, func(dst io.WriterAt, _ int64) error {
		if _, err := dst.WriteAt([]byte("abcd"), 0); err != nil {
			return err
		}
		// Fail the write syscall even though the previous space sample fit.
		writer := dst.(*rangeFile)
		writer.file = full
		_, err := writer.WriteAt([]byte("efgh"), 4)
		return err
	})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("write returned %v", err)
	}
	s, err = New(root)
	if err != nil {
		t.Fatal(err)
	}
	p.MaxBytes, p.Available = 8, 4
	_, err = s.ResumePut(t.Context(), p, nil, func(dst io.WriterAt, offset int64) error {
		if offset != 4 {
			t.Fatalf("resumed at %d", offset)
		}
		_, err := dst.WriteAt([]byte("efgh"), offset)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRechecksFreeSpaceAfterEviction(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old := writeSpec(t, s, "stale")
	held, err := os.Open(old.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	p := specPlan("fill")
	p.MinFreeBytes = 200
	p.AvailableNow = func() (int64, error) { return 200, nil }
	_, err = s.ResumePut(t.Context(), p, nil, func(io.WriterAt, int64) error {
		t.Fatal("started before blocks were released")
		return nil
	})
	if !errors.Is(err, ErrCacheFull) {
		t.Fatal(err)
	}
	if _, err := s.Stat(old.Digest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("did not try reclaiming space: %v", err)
	}
}

func TestCacheTrimAndClearConvergeAroundPins(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := writeSpec(t, s, "base")
	reader := writeSpec(t, s, "read")
	writeSpec(t, s, "cold")
	_, release, err := s.OpenPinned(reader.Digest)
	if err != nil {
		t.Fatal(err)
	}
	p := CachePlan{MaxBytes: 4, Available: 100, Pinned: map[string]bool{base.Digest: true}}
	stats, err := s.MaintainCache(p, false)
	if !errors.Is(err, ErrCacheFull) || stats.Used != 8 || stats.Protected != 8 || stats.Reclaimed != 4 {
		t.Fatalf("impossible trim: %+v %v", stats, err)
	}
	release()
	stats, err = s.MaintainCache(p, false)
	if err != nil || stats.Used != 4 || stats.Reclaimed != 4 {
		t.Fatalf("second trim: %+v %v", stats, err)
	}
	if err := os.WriteFile(s.prefetchPath(contentDigest("part")), []byte("pa"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.root, ".tmp", "upload-interrupted.partial"), []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	p.AvailableNow = func() (int64, error) { return 0, syscall.EIO }
	stats, err = s.MaintainCache(p, true)
	if err != nil || stats.Used != 4 || stats.Protected != 4 || stats.Reclaimed != 5 || len(stats.Files) != 1 || stats.Files[0].Digest != base.Digest {
		t.Fatalf("clear under pressure: %+v %v", stats, err)
	}
}

// A hard process stop cannot rely on ResumePut's deferred cleanup. In
// particular a decoder seek may have extended the file to its full size.
func TestCachePowerCutDuringSeek(t *testing.T) {
	const data = "abcdefgh"
	p := specPlan(data)
	if root := os.Getenv("CUELIGHT_TEST_CUT_DIR"); root != "" {
		s, err := New(root)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.ResumePut(t.Context(), p, nil, func(w io.WriterAt, off int64) error {
			if _, err := w.WriteAt([]byte(data[:2]), off); err != nil {
				return err
			}
			if _, err := w.WriteAt([]byte(data[6:]), 6); err != nil {
				return err
			}
			os.Exit(73)
			return nil
		})
		t.Fatalf("did not reach simulated power cut: %v", err)
	}
	root := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCachePowerCutDuringSeek$")
	cmd.Env = append(os.Environ(), "CUELIGHT_TEST_CUT_DIR="+root)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 73 {
		t.Fatalf("unexpected child exit: %v %s", err, out)
	}
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(p.Prefetch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published a partial file: %v", err)
	}
	obj, err := s.ResumePut(t.Context(), p, nil, func(w io.WriterAt, off int64) error {
		if off != 2 {
			t.Fatalf("resumed at %d instead of the contiguous prefix", off)
		}
		_, err := w.WriteAt([]byte(data[off:]), off)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(obj.Path); err != nil || string(got) != data {
		t.Fatalf("recovered bytes: %q, %v", got, err)
	}
}

func TestRecoveryAtCacheCommitBoundaries(t *testing.T) {
	for _, step := range []string{"created", "prefix", "seek", "assembled", "filled", "linked", "marked"} {
		t.Run(step, func(t *testing.T) {
			root := t.TempDir()
			s, err := New(root)
			if err != nil {
				t.Fatal(err)
			}
			p := specPlan("abcdefgh")
			prefix := s.prefetchPath(p.Prefetch)
			want := int64(2)
			switch step {
			case "created":
				want = 0
				err = os.WriteFile(prefix, nil, 0600)
			case "prefix":
				err = os.WriteFile(prefix, []byte("ab"), 0600)
			case "seek":
				err = os.WriteFile(s.seekPath(p.Prefetch)+"-2", []byte("ab\x00\x00\x00\x00gh"), 0600)
			case "assembled":
				want = 8
				err = os.WriteFile(s.seekPath(p.Prefetch)+"-2", []byte("abcdefgh"), 0600)
			case "filled":
				want = 8
				err = os.WriteFile(prefix, []byte("abcdefgh"), 0600)
			case "linked":
				obj, putErr := s.Put(strings.NewReader("abcdefgh"), p.Prefetch)
				if putErr != nil {
					t.Fatal(putErr)
				}
				err = os.Link(obj.Path, prefix)
			case "marked":
				writeSpec(t, s, "abcdefgh")
			}
			if err != nil {
				t.Fatal(err)
			}
			s, err = New(root)
			if err != nil {
				t.Fatal(err)
			}
			if step != "linked" && step != "marked" {
				_, err = s.ResumePut(t.Context(), p, nil, func(w io.WriterAt, off int64) error {
					if off != want || off == 8 {
						t.Fatalf("re-requesting wrong suffix: %d", off)
					}
					_, err := w.WriteAt([]byte("abcdefgh"[off:]), off)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			stats, err := s.MaintainCache(CachePlan{MaxBytes: 8, Available: 100, Now: time.Now()}, false)
			if err != nil || stats.Used != 8 || stats.Reserved != 0 || len(stats.Files) != 1 || stats.Files[0].Partial {
				t.Fatalf("restart: %+v %v", stats, err)
			}
			obj, err := s.Stat(p.Prefetch)
			if err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(obj.Path); err != nil || string(b) != "abcdefgh" {
				t.Fatalf("commit: %q %v", b, err)
			}
		})
	}
}
