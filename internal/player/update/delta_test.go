package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

func TestPiDeltaHandoff(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd CLI not installed")
	}
	key, trusted := testKeys(t)
	base := make([]byte, 3<<20)
	rng := rand.NewChaCha8([32]byte{7})
	rng.Read(base)
	target := bytes.Clone(base)
	rng.Read(target[:1200000])
	file := func(path string, data []byte) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	inputs := t.TempDir()
	patch, err := exec.Command("zstd", "-q", "-3", "--long=28", "--patch-from="+file(filepath.Join(inputs, "base"), base), "-c", file(filepath.Join(inputs, "target"), target)).Output()
	if err != nil {
		t.Fatal(err)
	}
	digest := func(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
	h := updates.PiHeader{KeyID: "test", Kind: "delta", Version: "1.2.0", Platform: "linux-arm64", Base: digest(base), Target: digest(target), TargetSize: int64(len(target)), Size: int64(len(patch))}
	for part := range slices.Chunk(patch, updates.PiChunkSize) {
		h.Chunks = append(h.Chunks, digest(part))
	}
	var buf bytes.Buffer
	if err := updates.WritePiHeader(&buf, h, key); err != nil {
		t.Fatal(err)
	}
	start := buf.Len()
	buf.Write(patch)
	for _, mode := range []string{"resume", "missing-base", "corrupt-base", "bad-signature"} {
		t.Run(mode, func(t *testing.T) {
			data := bytes.Clone(buf.Bytes())
			if mode == "bad-signature" {
				data[start-1] ^= 1
			}
			r := newRelease(t, h.Version, key, map[string][]byte{
				"arm.AppImage": target, "delta.cpb": data, "latest-linux-arm64.yml": []byte("files:\n  - url: arm.AppImage\n"),
			}, func(name string) updates.Artifact {
				format := strings.ToLower(filepath.Ext(name)[1:])
				if name == "delta.cpb" {
					format = updates.PiDeltaPrefix + h.Base
				}
				return updates.Artifact{Component: updates.ComponentDesktop, OS: "linux", Arch: "arm64", Format: format}
			})
			control := newFakeControl(t, r)
			dir := t.TempDir()
			seed := filepath.Join(dir, "1.1.0", "previous.AppImage")
			if mode != "missing-base" {
				file(seed, base)
			}
			if mode == "corrupt-base" {
				file(seed, []byte("damaged"))
			}
			if mode == "resume" {
				prefix := bytes.Clone(data[:start+updates.PiChunkSize+31])
				prefix[len(prefix)-1] ^= 1
				file(filepath.Join(dir, h.Version, "delta.cpb.partial"), prefix)
				file(filepath.Join(dir, h.Version, "arm.AppImage.rebuilding"), []byte("interrupted"))
			}
			var handoff string
			m, err := NewManager(Config{Kiosk: true, Method: MethodDesktop, OS: "linux", Arch: "arm64", RunningVersion: "1.1.0", Dir: dir, Trusted: trusted, ControlURL: control.server.URL, HTTP: control.server.Client(), Handoff: func(_ context.Context, _ string, path string) error { handoff = path; return nil }})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "resume" {
				m.config.FreeBytes = func(path string) (int64, error) {
					if _, err := os.Stat(filepath.Join(path, "arm.AppImage.rebuilding")); err == nil {
						return diskReserve + 1<<20, nil // feed fits, reconstruction doesn't
					}
					return diskReserve + h.TargetSize + 1<<20, nil
				}
			}
			err = m.process(t.Context(), *control.target(h.Version))
			requests := strings.Join(control.artifactRequests(), "\n")
			if mode == "bad-signature" {
				if err == nil || !strings.Contains(err.Error(), "signature") || handoff != "" || strings.Contains(requests, h.Target) {
					t.Fatalf("unauthenticated update: %v %s", err, requests)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(handoff, "arm.AppImage"))
			if err != nil || !bytes.Equal(got, target) {
				t.Fatalf("wrong trial: %v", err)
			}
			if mode == "resume" {
				if strings.Contains(requests, h.Target) || !strings.Contains(requests, fmt.Sprintf("bytes=%d-", start+updates.PiChunkSize)) {
					t.Fatalf("did not resume verified chunks: %s", requests)
				}
				if retained, err := os.ReadFile(seed); err != nil || !bytes.Equal(retained, base) {
					t.Fatal("lost running base before health check")
				}
			} else if !strings.Contains(requests, h.Target) || strings.Contains(requests, digest(data)) {
				t.Fatalf("wrong fallback: %s", requests)
			}
		})
	}
}
