package importer

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Re-exec only the clean-environment child. Landlock applies to the calling
// thread and its descendants, so stay on that thread through exec. The worker
// cannot start control, read its config or inherit any of its open services.
func init() {
	if len(os.Args) < 6 || os.Args[1] != "--cuelight-import-worker" {
		return
	}
	runtime.LockOSThread()
	port, err := strconv.ParseUint(os.Args[2], 10, 16)
	if err != nil || confine(port, os.Args[3:6]) != nil {
		os.Exit(125)
	}
	unix.Exec(os.Args[5], os.Args[5:], os.Environ())
	os.Exit(126)
}

func (w worker) run(ctx context.Context, port int, input io.Reader, output, detail io.Writer, binary string, args ...string) error {
	argv := []string{"--cuelight-import-worker", strconv.Itoa(port), w.ffmpeg, w.ffprobe, binary}
	cmd := exec.CommandContext(ctx, "/proc/self/exe", append(argv, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + w.dir, "TMPDIR=" + w.dir, "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1", "OPENBLAS_NUM_THREADS=1"}
	cmd.Dir = w.dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, output, detail
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true, Pdeathsig: unix.SIGKILL}
	cmd.Cancel = func() error { return unix.Kill(-cmd.Process.Pid, unix.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && (exit.ExitCode() == 125 || exit.ExitCode() == 126) {
		return errSandbox
	}
	return err
}

// Require Landlock ABI 4 (Linux 6.7+). There is deliberately no unsandboxed
// fallback. The probe gets no TCP at all. For yt-dlp only the ephemeral proxy
// port is permitted, including for any downloader or postprocessor it starts.
func confine(port uint64, binaries []string) error {
	const read = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR | unix.LANDLOCK_ACCESS_FS_EXECUTE
	const write = unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_MAKE_SYM
	const denied = unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK | unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	for resource, limit := range map[int]uint64{unix.RLIMIT_FSIZE: maxBytes, unix.RLIMIT_CORE: 0, unix.RLIMIT_AS: 2 << 30} {
		if err := unix.Setrlimit(resource, &unix.Rlimit{Cur: limit, Max: limit}); err != nil {
			return err
		}
	}
	// Use only the v4 prefix; later kernels append optional fields.
	rules := unix.LandlockRulesetAttr{Access_fs: read | write | denied, Access_net: unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&rules)), unsafe.Offsetof(rules.Scoped), 0)
	if errno != 0 {
		return errno
	}
	defer unix.Close(int(fd))
	add := func(kind uintptr, attr unsafe.Pointer) error {
		_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, kind, uintptr(attr), 0, 0, 0)
		if errno != 0 {
			return errno
		}
		return nil
	}
	if port != 0 {
		const netPort = 2 // LANDLOCK_RULE_NET_PORT
		attr := [2]uint64{unix.LANDLOCK_ACCESS_NET_CONNECT_TCP, port}
		if err := add(netPort, unsafe.Pointer(&attr)); err != nil {
			return err
		}
	}
	allow := func(path string, access uint64) error {
		dir, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return err
		}
		defer unix.Close(dir)
		attr := unix.LandlockPathBeneathAttr{Parent_fd: int32(dir), Allowed_access: access}
		return add(unix.LANDLOCK_RULE_PATH_BENEATH, unsafe.Pointer(&attr))
	}
	if err := allow(".", read|write); err != nil {
		return err
	}
	for _, path := range []string{"/usr", "/bin", "/lib", "/lib64", "/etc/ssl/certs"} {
		if err := allow(path, read); err != nil {
			return err
		}
	}
	for _, path := range []string{"/dev/urandom", "/dev/random", "/etc/ld.so.cache", "/etc/localtime", "/etc/hosts", "/etc/nsswitch.conf"} {
		if err := allow(path, unix.LANDLOCK_ACCESS_FS_READ_FILE); err != nil {
			return err
		}
	}
	if err := allow("/dev/null", unix.LANDLOCK_ACCESS_FS_READ_FILE|unix.LANDLOCK_ACCESS_FS_WRITE_FILE); err != nil {
		return err
	}
	// Support standalone executables and their adjacent conda/venv libraries,
	// not the containing service account's home or the control state directory.
	for _, path := range binaries {
		if err := allow(path, unix.LANDLOCK_ACCESS_FS_READ_FILE|unix.LANDLOCK_ACCESS_FS_EXECUTE); err != nil {
			return err
		}
		bin := filepath.Dir(path)
		if filepath.Base(bin) != "bin" {
			continue
		}
		if err := allow(filepath.Join(bin, "..", "lib"), read); err != nil {
			return err
		}
		if err := allow(filepath.Join(bin, "..", "pyvenv.cfg"), unix.LANDLOCK_ACCESS_FS_READ_FILE); err != nil {
			return err
		}
		if python, err := filepath.EvalSymlinks(filepath.Join(bin, "python")); err == nil {
			if err := allow(python, unix.LANDLOCK_ACCESS_FS_READ_FILE|unix.LANDLOCK_ACCESS_FS_EXECUTE); err != nil {
				return err
			}
			if err := allow(filepath.Join(filepath.Dir(python), "..", "lib"), read); err != nil {
				return err
			}
		}
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

func (w worker) openVideo() (*os.File, error) {
	// Never follow a worker-created link or block opening a special file.
	file, err := os.OpenFile(filepath.Join(w.dir, "video.mp4"), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, errSize
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
		file.Close()
		return nil, errSize
	}
	return file, nil
}
