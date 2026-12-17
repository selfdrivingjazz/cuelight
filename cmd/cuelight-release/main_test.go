package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

func TestVerifiedLinuxInstallerSelection(t *testing.T) {
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trusted := map[string]ed25519.PublicKey{"test": public}
	manifest := updates.Manifest{Schema: 1, Product: updates.Product, Version: "1.2.3", Channel: updates.ChannelStable, PublishedAt: time.Now(), MinimumProtocolVersion: "1.0"}
	for _, arch := range []string{"amd64", "arm64"} {
		manifest.Artifacts = append(manifest.Artifacts, updates.Artifact{Component: updates.ComponentDesktop, OS: "linux", Arch: arch, Format: "appimage", Name: arch + ".AppImage", Size: 1, SHA256: strings.Repeat("ab", 32)})
	}
	envelope, err := updates.Sign(manifest, "test", key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "release.json")
	verify := func() (string, error) {
		doc, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		err = runVerify([]string{"--manifest", path, "--linux-appimage", "arm64"}, trusted, &out, io.Discard)
		return out.String(), err
	}
	if got, err := verify(); err != nil || got != "arm64.AppImage\t"+manifest.Artifacts[1].SHA256+"\t1.2.3\tarm64\n" {
		t.Fatalf("verified selection: %q, %v", got, err)
	}
	envelope.Manifest = []byte(strings.Replace(string(envelope.Manifest), "arm64.AppImage", "replacement.AppImage", 1))
	if got, err := verify(); err == nil || got != "" {
		t.Fatalf("tampered installer selected: %q, %v", got, err)
	}
}
