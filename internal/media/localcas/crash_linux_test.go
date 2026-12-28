package localcas

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// An assignment poll must never wait for abandoned sparse EOFs to be
// hashed. Inotify tests the actual I/O, independent of host disk speed.
func TestBootInventoryDoesNotReadAbandonedSeek(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := s.seekPath(contentDigest("no authority")) + "-4"
	if err := os.WriteFile(path, []byte("head"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 3<<30); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if _, err := unix.InotifyAddWatch(fd, path, unix.IN_OPEN|unix.IN_ACCESS); err != nil {
		t.Fatal(err)
	}
	stats, err := s.MaintainCache(CachePlan{MaxBytes: math.MaxInt64, Available: 2 << 30}, false)
	if err != nil || len(stats.Files) != 1 || !stats.Files[0].Partial {
		t.Fatalf("orphan inventory: %+v %v", stats, err)
	}
	var events [4096]byte
	if n, err := unix.Read(fd, events[:]); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("startup opened or read sparse contents: %d event bytes, err=%v", n, err)
	}
}

func TestDeclinedSparseJoinCannotExposeAnOldTail(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const extent = 4096
	data := bytes.Repeat([]byte("abcd"), 128<<10)
	p := specPlan(string(data))
	p.Managed = true
	p.MaxBytes, p.PrefetchLimit, p.Available = p.Required, p.Required, 1<<20
	p.AvailableNow = func() (int64, error) { return p.Available, nil }
	p.DiskHeadroom = WriteHeadroom
	seek, err := os.Create(s.seekPath(p.Prefetch) + "-4096")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seek.Write(data[:extent]); err != nil {
		t.Fatal(err)
	}
	// An interrupted late range left a stale last block beyond a real
	// hole. Its EOF matches the expected complete object.
	if _, err := seek.WriteAt(bytes.Repeat([]byte("x"), extent), p.Required-extent); err != nil {
		t.Fatal(err)
	}
	info, err := seek.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := seek.Close(); err != nil {
		t.Fatal(err)
	}
	if info.Size() != p.Required || info.Sys().(*syscall.Stat_t).Blocks*512 >= p.Required {
		t.Fatal("fixture did not leave a sparse file")
	}
	belowFloor := p
	belowFloor.MinFreeBytes = p.Available + 1
	if _, err := s.Reserve(belowFloor); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("admitted recovered seek below disk floor: %v", err)
	}
	r, err := s.Reserve(p)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Recovered() {
		t.Fatal("mistook sparse tail for a fresh transfer")
	}
	r.Release()

	entered, proceed := make(chan int64, 1), make(chan struct{})
	done := make(chan error, 1)
	admitted := make(chan struct{})
	go func() {
		_, err := s.ResumePut(t.Context(), p, admitted, func(dst io.WriterAt, off int64) error {
			entered <- off
			select {
			case <-proceed:
			case <-t.Context().Done():
				return t.Context().Err()
			}
			_, err := dst.WriteAt(data[off:], off)
			return err
		})
		done <- err
	}()
	select {
	case off := <-entered:
		if off != extent {
			t.Fatalf("recovery started at %d instead of the saved prefix boundary", off)
		}
	case err := <-done:
		t.Fatalf("skipped recovery: %v", err)
	}
	select {
	case <-admitted:
		t.Fatal("admitted reader during sparse recovery")
	default:
	}
	if _, release, err := s.OpenPartialPinned(p.Prefetch); !errors.Is(err, os.ErrNotExist) {
		if release != nil {
			release()
		}
		t.Fatalf("unverified tail reachable: %v", err)
	}
	close(proceed)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f, release, err := s.OpenPinned(p.Prefetch)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	tail := make([]byte, extent)
	if _, err := f.ReadAt(tail, p.Required-extent); err != nil || !bytes.Equal(tail, data[len(data)-extent:]) {
		t.Fatalf("served stale decoder tail: %v", err)
	}
}

type crashTrial struct {
	data                     []byte
	prefix, tail, cut, phase int
}

func newCrashTrial(seed int) crashTrial {
	r := rand.New(rand.NewPCG(0xab17, uint64(seed)))
	data := make([]byte, 8192+r.IntN(24576))
	for i := range data {
		data[i] = byte(1 + r.IntN(255))
	}
	prefix := 1 + r.IntN(len(data)/3)
	tail := len(data) - 1 - r.IntN(len(data)/3)
	return crashTrial{data, prefix, tail, 1 + r.IntN(prefix), seed % 12}
}

func (x crashTrial) plan() CachePlan {
	p := specPlan(string(x.data))
	p.MaxBytes, p.PrefetchLimit, p.Available = int64(len(x.data)), int64(len(x.data)), 1<<20
	p.Managed = true
	p.DiskHeadroom = WriteHeadroom
	return p
}

// Run only in a fresh test child. SIGKILL bypasses the writer's defers.
// The parent additionally drops or damages unsynced bytes in selected trials;
// killing a process alone leaves the kernel's page cache intact.
func (x crashTrial) runUntilKilled(t *testing.T, root string) {
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	p := x.plan()
	kill := func() { t.Fatal(syscall.Kill(os.Getpid(), syscall.SIGKILL)) }
	_, err = s.ResumePut(t.Context(), p, nil, func(dst io.WriterAt, offset int64) error {
		if offset != 0 {
			t.Fatalf("unexpected initial offset %d", offset)
		}
		write := func(lo, hi int) {
			if n, err := dst.WriteAt(x.data[lo:hi], int64(lo)); err != nil || n != hi-lo {
				t.Fatalf("write: %d %v", n, err)
			}
		}
		if x.phase == 0 {
			kill()
		}
		write(0, x.prefix)
		switch x.phase {
		case 1, 2, 3:
			kill()
		case 4, 5, 6, 7:
			write(x.tail, len(x.data))
			if x.phase == 4 || x.phase == 5 {
				kill()
			}
			write(x.prefix, x.tail)
			kill()
		default:
			write(x.prefix, len(x.data))
		}
		file := dst.(*rangeFile).file
		switch x.phase {
		case 8: // Complete but not yet synced.
			kill()
		case 9: // Data durable, canonical name absent.
			if err := file.Sync(); err != nil {
				t.Fatal(err)
			}
			kill()
		case 10: // Link durable, temporary hard link still present.
			if _, err := s.commit(file, file.Name(), p.Required, p.Prefetch, p.Prefetch); err != nil {
				t.Fatal(err)
			}
			kill()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	kill() // Marker replaced and bytes published.
}

func (x crashTrial) restart(t *testing.T, root string) int {
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	p := x.plan()
	path := s.prefetchPath(p.Prefetch)
	if x.phase == 5 || x.phase == 7 {
		path = s.seekPath(p.Prefetch) + "-" + strconv.Itoa(x.prefix)
	}
	switch x.phase {
	case 2:
		if err := os.Truncate(path, int64(x.cut)); err != nil {
			t.Fatal(err)
		}
	case 3, 5, 7:
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(make([]byte, x.cut), 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	boot := CachePlan{MaxBytes: p.MaxBytes, Available: p.Available, Now: p.Now, Managed: true}
	if _, err := s.MaintainCache(boot, false); err != nil {
		t.Fatal(err)
	}
	fetches := 0
	if _, err := s.Stat(p.Prefetch); errors.Is(err, os.ErrNotExist) {
		admitted := make(chan struct{})
		_, err = s.ResumePut(t.Context(), p, admitted, func(dst io.WriterAt, off int64) error {
			fetches++
			if x.phase != 0 {
				select {
				case <-admitted:
					t.Fatal("published unverified crash bytes")
				default:
				}
				if _, release, err := s.OpenPartialPinned(p.Prefetch); err == nil {
					release()
					t.Fatal("recovered extent escaped through partial reader")
				}
			}
			if fetches == 1 && (x.phase == 1 || x.phase == 4) && off != int64(x.prefix) {
				t.Fatalf("lost prefix: %d", off)
			}
			if fetches == 1 && x.phase == 2 && off != int64(x.cut) {
				t.Fatalf("lost durable suffix boundary: %d", off)
			}
			if fetches > 2 || fetches == 2 && off != 0 {
				t.Fatalf("unbounded/damaged retry %d at %d", fetches, off)
			}
			_, err := dst.WriteAt(x.data[off:], off)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if (x.phase == 6 || x.phase >= 8) && fetches != 0 {
		t.Fatalf("refetched complete file %d times", fetches)
	}
	file, release, err := s.OpenPinned(p.Prefetch)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	got, err := io.ReadAll(file)
	if err != nil || !bytes.Equal(got, x.data) {
		t.Fatalf("bad playback after crash: bytes=%d err=%v", len(got), err)
	}
	stats, err := s.MaintainCache(boot, false)
	if err != nil || stats.Used != p.Required || stats.Reserved != 0 || stats.Protected != p.Required || len(stats.Files) != 1 {
		t.Fatalf("leaked storage: %+v %v", stats, err)
	}
	return fetches
}

func TestCacheCrashRecovery(t *testing.T) {
	if args := flag.Args(); len(args) == 3 && args[0] == "crash-cas-child" {
		seed, err := strconv.Atoi(args[1])
		if err != nil {
			t.Fatal(err)
		}
		newCrashTrial(seed).runUntilKilled(t, args[2])
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	trials := 12
	if raw := os.Getenv("CUELIGHT_CRASH_TRIALS"); raw != "" {
		trials, err = strconv.Atoi(raw)
		if err != nil || trials < 12 || trials > 1200 {
			t.Fatal("CUELIGHT_CRASH_TRIALS must be between 12 and 1200")
		}
	}
	base := t.TempDir()
	var reused, repaired int
	for seed := range trials {
		root := filepath.Join(base, strconv.Itoa(seed))
		cmd := exec.Command(exe, "-test.run=^TestCacheCrashRecovery$", "--", "crash-cas-child", strconv.Itoa(seed), root)
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("trial %d did not reach crash: %v %s", seed, err, output)
		}
		switch newCrashTrial(seed).restart(t, root) {
		case 0:
			reused++
		case 2:
			repaired++
		}
	}
	t.Logf("%d SIGKILL trials; %d complete files reused with no fetch, %d damaged prefixes repaired with one clean retry", trials, reused, repaired)
}
