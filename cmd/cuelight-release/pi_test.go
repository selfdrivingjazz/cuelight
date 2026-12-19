package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

func TestPiPatchBeforeSigning(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd is required by the release builder")
	}
	dir := t.TempDir()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	base, image, out := filepath.Join(dir, "base"), filepath.Join(dir, "image"), filepath.Join(dir, "patch")
	data := make([]byte, 1<<20)
	_, _ = rand.NewChaCha8([32]byte{72}).Read(data)
	if err := os.WriteFile(base, data, 0600); err != nil {
		t.Fatal(err)
	}
	h := updates.PiHeader{KeyID: "test", Kind: "delta", Platform: "linux-arm64", Version: "1.2.3",
		Base: fmt.Sprintf("%x", sha256.Sum256(data)), TargetSize: int64(len(data)), Target: strings.Repeat("0", 64)}
	copy(data[6150:], "small change to player")
	if err := os.WriteFile(image, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := makeDelta(base, image, out, h, key, io.Discard); err == nil {
		t.Fatal("signed a patch for a different target")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("left a patch for a different target in release directory")
	}
	h.Target = fmt.Sprintf("%x", sha256.Sum256(data))
	if err := makeDelta(base, image, out, h, key, os.Stderr); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	target := updates.Artifact{Component: updates.ComponentDesktop, OS: "linux", Arch: "arm64", Format: "appimage", SHA256: h.Target, Size: h.TargetSize}
	signed, err := updates.ReadPiHeader(file, map[string]ed25519.PublicKey{h.KeyID: pub}, h.Version, target, h.Base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signed.VerifyPayload(file); err != nil {
		t.Fatal(err)
	}
}
