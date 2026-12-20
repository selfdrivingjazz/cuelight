package software

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

type setupRepository struct {
	Repository
	release Release
}

func (r *setupRepository) PutSoftwareRelease(_ context.Context, release Release) (bool, error) {
	r.release = release
	return true, nil
}
func (r *setupRepository) GetSoftwareRelease(context.Context, string) (Release, error) {
	return r.release, nil
}
func (r *setupRepository) MarkSoftwareArtifactReady(_ context.Context, _, name string) error {
	for i, a := range r.release.Artifacts {
		if a.Name == name {
			r.release.Artifacts[i].Ready = true
			return nil
		}
	}
	return ErrNotFound
}

func TestPiSetupImportAndRange(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cas, err := localcas.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := Service{Repository: &setupRepository{}, Blobs: cas, PiSetupDir: t.TempDir(), Trusted: map[string]ed25519.PublicKey{"test": pub}}
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	digest := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	image := []byte("arm64 AppImage")
	payload := []byte("the entire setup payload")
	h := updates.PiHeader{KeyID: "test", Version: "1.0.0", Kind: "setup", Target: digest(image), TargetSize: int64(len(image)), Platform: "linux-arm64", Size: int64(len(payload)), Chunks: []string{digest(payload)}}
	var buf bytes.Buffer
	if err := updates.WritePiHeader(&buf, h, key); err != nil {
		t.Fatal(err)
	}
	buf.Write(payload)
	doc := updates.Manifest{Schema: 1, Product: updates.Product, Version: h.Version, Channel: updates.ChannelStable, MinimumProtocolVersion: "1.0", PublishedAt: time.Now(), Artifacts: []updates.Artifact{{Name: "pi.AppImage", Component: updates.ComponentDesktop, OS: "linux", Arch: "arm64", Format: "appimage", Size: h.TargetSize, SHA256: h.Target}}}
	env, err := updates.Sign(doc, "test", key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	write(updates.ManifestFileName, data)
	write("pi.AppImage", image)
	write(updates.PiSetupName, buf.Bytes())
	if _, err := s.ImportDir(t.Context(), SourceCLI, dir); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []int{0, buf.Len() - len(payload) - 1, buf.Len() - 1} {
		bad := bytes.Clone(buf.Bytes())
		bad[pos] ^= 1
		write(updates.PiSetupName, bad)
		if _, err := s.ImportDir(t.Context(), SourceCLI, dir); err == nil {
			t.Fatalf("published tampered byte %d", pos)
		}
	}
	r := httptest.NewRequest("GET", "/updates/1.0.0/pi-setup.cpb", nil)
	r.Header.Set("Range", fmt.Sprintf("bytes=%d-", buf.Len()-len(payload)))
	r.Header.Set("If-Range", `"`+digest(buf.Bytes()[:buf.Len()-len(payload)])+`"`)
	w := httptest.NewRecorder()
	NewPublicHandler(&s).ServeHTTP(w, r)
	if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), payload) {
		t.Fatalf("setup unavailable or replaced: %d %s", w.Code, w.Body.String())
	}
	// A correctly signed outer release must not launder a malformed delta header.
	badDelta := bytes.Clone(buf.Bytes())
	badDelta[9] ^= 1
	doc.Artifacts = append(doc.Artifacts, updates.Artifact{Name: "latest-linux-arm64.yml", Component: updates.ComponentDesktop, OS: "linux", Arch: "arm64", Format: "yml", Size: 4, SHA256: digest([]byte("feed"))})
	write("latest-linux-arm64.yml", []byte("feed"))
	doc.Artifacts = append(doc.Artifacts, updates.Artifact{Name: "bad.cpb", Component: updates.ComponentDesktop, OS: "linux", Arch: "arm64", Format: updates.PiDeltaPrefix + digest([]byte("older")), Size: int64(len(badDelta)), SHA256: digest(badDelta)})
	env, err = updates.Sign(doc, "test", key)
	if err != nil {
		t.Fatal(err)
	}
	data, err = json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	write(updates.ManifestFileName, data)
	write(updates.PiSetupName, buf.Bytes())
	if _, err := s.ImportDir(t.Context(), SourceCLI, dir); err != nil {
		t.Fatal(err)
	}
	desktop := &client.CapabilityReport{Platform: "linux", Architecture: "arm64", UpdateMethod: MethodDesktop}
	release := s.Repository.(*setupRepository).release
	if !installable(release, desktop) {
		t.Fatal("a missing patch blocked the full installer")
	}
	release.Artifacts[0].Ready = false
	if installable(release, desktop) {
		t.Fatal("allowed rollout without the full AppImage")
	}
	write("bad.cpb", badDelta)
	if _, err := s.ImportDir(t.Context(), SourceCLI, dir); err == nil {
		t.Fatal("accepted invalid delta header")
	}
}
