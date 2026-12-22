package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func requireSandbox(t *testing.T) {
	t.Helper()
	version, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 || version < 4 {
		t.Skip("requires Linux Landlock ABI 4")
	}
}

func TestWorkerIsolation(t *testing.T) {
	requireSandbox(t)
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("requires system Python")
	}
	t.Setenv("CONTROL_TEST_SECRET", "not-for-extractor")
	private := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(private, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	w := worker{dir: t.TempDir(), ffmpeg: "/bin/true", ffprobe: "/bin/true"}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected direct request") }))
	defer server.Close()
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := w.run(ctx, 0, nil, &out, nil, "/usr/bin/python3", "-c", `
import os, resource, socket, sys
assert 'CONTROL_TEST_SECRET' not in os.environ
assert os.environ['HOME'] == os.getcwd()
assert resource.getrlimit(resource.RLIMIT_FSIZE)[1] == 256*1024*1024
try: open(sys.argv[1])
except PermissionError: pass
else: sys.exit(1)
try: socket.create_connection(('127.0.0.1',int(sys.argv[2])))
except PermissionError: pass
else: sys.exit(1)
print('isolated')`, private, strings.Split(server.URL, ":")[2])
	if err != nil || out.String() != "isolated\n" {
		t.Fatalf("worker isolation: %v, %q", err, out.String())
	}
	for _, makeFile := range []func(string) error{
		func(path string) error { return os.Symlink(private, path) },
		func(path string) error { return os.WriteFile(path, nil, 0600) },
		func(path string) error { return os.Truncate(path, maxBytes+1) },
	} {
		path := filepath.Join(w.dir, "video.mp4")
		if err := makeFile(path); err != nil {
			t.Fatal(err)
		}
		if file, err := w.openVideo(); err == nil {
			file.Close()
			t.Fatal("accepted unsafe file")
		}
		if info, _ := os.Lstat(path); info.Mode()&os.ModeSymlink != 0 {
			os.Remove(path)
		}
	}
}

func TestPlayWebFallback(t *testing.T) {
	requireSandbox(t)
	root := t.TempDir()
	binary := filepath.Join(root, "extractor")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'ERROR: Unsupported URL: webpage' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(root, "scratch")
	t.Setenv("CUELIGHT_CONTROL_VIDEO_SCRATCH", scratch)
	t.Setenv("CUELIGHT_CONTROL_YT_DLP", binary)
	t.Setenv("CUELIGHT_CONTROL_FFMPEG", "/bin/true")
	t.Setenv("CUELIGHT_CONTROL_FFPROBE", "/bin/true")
	const raw = "https://1.1.1.1/page?signature=private"
	choice := int64(7)
	var nodeClass string
	page := func(status int, frameOptions string) Service {
		return testPages(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			choice++ // another viewer chose a channel during the page check
			w.Header().Set("X-Frame-Options", frameOptions)
			w.WriteHeader(status)
		}))
	}
	created := 0
	call := func(ctx context.Context, op string, args map[string]any) (json.RawMessage, error) {
		switch op {
		case "listNodes":
			return json.RawMessage(fmt.Sprintf(`{"items":[{"id":"screen","name":"Screen","nodeClass":%q,"choiceRevision":%d}]}`, nodeClass, choice)), nil
		case "createMedia":
			created++
			body := args["body"].(map[string]any)
			if body["kind"] != "web" || body["url"] != raw || body["appAccess"] == true || strings.Contains(body["title"].(string), "private") {
				t.Fatal("web creation must preserve the URL without granting app access or leaking signed queries into titles")
			}
			return json.RawMessage(`{"id":"page","kind":"web","title":"Schedule","url":"https://1.1.1.1/page?signature=private"}`), nil
		case "putNodeAssignment":
			if args["expectedChoiceRevision"] != choice-1 {
				t.Fatalf("web import lost original choice: %v, current %d", args, choice)
			}
			if args["nodeId"] != "screen" || args["ifMatch"] != `"generation:0"` || args["body"].(map[string]any)["mediaId"] != "page" {
				t.Fatalf("bad initial assignment: %v", args)
			}
			return json.RawMessage(`{"desiredGeneration":1,"releaseDigest":"page"}`), nil
		case "getNodeStatus":
			return json.RawMessage(fmt.Sprintf(`{"observedGeneration":1,"renderingReleaseDigest":"page","currentContent":{"state":"playing","releaseDigest":"page"},"reportedAt":%q}`, time.Now().UTC().Format(time.RFC3339Nano))), nil
		default:
			t.Fatalf("unexpected %s", op)
			return nil, nil
		}
	}
	for _, status := range []int{200, 401, 403} {
		if status != 200 {
			if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'ERROR: [generic] HTTP Error: access denied' >&2\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		warning := ""
		if status != 200 {
			warning = fmt.Sprintf("Site blocked the import check (HTTP %d). Added as a web page.", status)
		}
		nodeClass = "native"
		got, err := page(status, "SAMEORIGIN").Play(t.Context(), call, "screen", raw, "")
		var played struct {
			Playing bool
			Warning string
		}
		if err != nil || json.Unmarshal(got, &played) != nil || !played.Playing || played.Warning != warning || bytes.Contains(got, []byte("private")) {
			t.Fatalf("unexpected play response %s: %v", got, err)
		}
		media, err := page(status, "").Import(t.Context(), call, raw, "https://cable.example.org")
		var saved item
		if err != nil || json.Unmarshal(media, &saved) != nil || saved.ID != "page" || saved.Kind != "web" || saved.Warning != warning || bytes.Contains(media, []byte("private")) {
			t.Fatalf("unexpected import response %s: %v", media, err)
		}
	}
	before := created
	service := page(403, "SAMEORIGIN")
	const refused = "Site refused embedding (HTTP 403; X-Frame-Options: SAMEORIGIN). Use the site's embed URL."
	if _, err := service.Import(t.Context(), call, raw, "https://cable.example.org"); Message(err) != refused {
		t.Fatalf("framed import: %v", err)
	}
	nodeClass = "browser"
	if _, err := service.Play(t.Context(), call, "screen", raw, ""); Message(err) != refused {
		t.Fatalf("browser play: %v", err)
	}
	if _, err := service.Import(t.Context(), call, "https://10.0.0.2/", ""); !errors.Is(err, errPublic) {
		t.Fatalf("private import: %v", err)
	}
	if _, err := service.Import(t.Context(), call, "http://1.1.1.1/", ""); !errors.Is(err, errHTTPS) {
		t.Fatalf("insecure import: %v", err)
	}
	if created != before {
		t.Fatal("created media for a refused page")
	}
	if _, err := service.Import(t.Context(), call, "https://1.1.1.1/video.mp4", ""); !errors.Is(err, errExtract) {
		t.Fatalf("unexpected direct video fallback: %v", err)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Fatalf("scratch not cleaned: %v %v", entries, err)
	}
}

// Exercise the installed extractor and probe without any external
// requests. The test dialer maps only the already-validated public IP to the
// fixture. Every other destination, including the redirect, must be refused.
func TestRealWorker(t *testing.T) {
	requireSandbox(t)
	for key, tool := range map[string]string{"YT_DLP": "yt-dlp", "FFMPEG": "ffmpeg", "FFPROBE": "ffprobe"} {
		binary, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("requires %s", tool)
		}
		t.Setenv("CUELIGHT_CONTROL_"+key, binary)
	}
	t.Setenv("CUELIGHT_CONTROL_VIDEO_SCRATCH", t.TempDir())
	path := filepath.Join(t.TempDir(), "fixture.mp4")
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=2", "-t", "1", "-c:v", "libx264", "-threads", "1", path)
	if err := cmd.Run(); err != nil {
		t.Fatalf("create MP4 fixture: %v", err)
	}
	fixture, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "http://127.0.0.1/private", http.StatusFound)
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<!doctype html><title>Schedule</title>")
		case "/video.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(fixture))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		path string
		want error
	}{{"/video.mp4", nil}, {"/redirect", errPublic}, {"/page", errWebPage}, {"/missing", errMetadata}} {
		t.Run(tc.path[1:], func(t *testing.T) {
			w, err := newWorker()
			if err != nil {
				t.Fatal(err)
			}
			w.gateway = gateway{
				dns: func(_ context.Context, network, host string) ([]netip.Addr, error) {
					if host != "video.example.org." || network != "ip" {
						t.Errorf("unexpected resolution: %q", host)
					}
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				},
				dial: func(ctx context.Context, network, address string) (net.Conn, error) {
					if address != "93.184.216.34:80" {
						t.Errorf("unexpected dial: %q", address)
						return nil, errPublic
					}
					return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
				},
			}
			u, _ := url.Parse("http://video.example.org" + tc.path)
			before := requests.Load()
			_, err = w.download(t.Context(), u)
			if !errors.Is(err, tc.want) || requests.Load() == before {
				t.Fatalf("download: %v, want %v; requests: %d", err, tc.want, requests.Load()-before)
			}
			if tc.want == nil {
				video, err := os.ReadFile(filepath.Join(w.dir, "video.mp4"))
				if err != nil || !bytes.Equal(video, fixture) {
					t.Fatalf("video content mismatch: %v", err)
				}
			}
		})
	}
}
