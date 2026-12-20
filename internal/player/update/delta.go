package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

// The running slot is unpacked, not byte-identical to the signed AppImage.
// Keep the verified seed/staged image under updates/<running version>.
func (m *Manager) fetchKiosk(ctx context.Context, origin, dir string, manifest updates.Manifest, image updates.Artifact) error {
	out := filepath.Join(dir, image.Name)
	// A power cut can leave most of an AppImage here. Reclaim those blocks
	// before either the delta or full download checks available space.
	if err := os.Remove(out + ".rebuilding"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	full := func() error { return m.fetchAll(ctx, origin, dir, []updates.Artifact{image}) }
	if image.Arch != "arm64" || !hasDelta(manifest) {
		return full()
	}
	if ok, err := fileMatches(out, image); err != nil || ok {
		return err
	}
	decoder, err := exec.LookPath("zstd")
	if err != nil {
		return full()
	}
	baseDir := filepath.Join(m.config.Dir, m.config.RunningVersion)
	entries, err := os.ReadDir(baseDir)
	if errors.Is(err, os.ErrNotExist) {
		return full()
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".AppImage") {
			continue
		}
		base := filepath.Join(baseDir, entry.Name())
		sum, err := imageDigest(base)
		if err != nil {
			return err
		}
		patch, ok := manifest.Find(updates.ComponentDesktop, "linux", "arm64", updates.PiDeltaPrefix+sum)
		if !ok || patch.Size >= image.Size*9/10 {
			continue
		}
		path := filepath.Join(dir, patch.Name)
		if err := m.resumePatch(path+".partial", manifest.Version, image, sum); err != nil {
			return err
		}
		if m.config.FreeBytes != nil {
			missing, err := missingBytes(path, patch)
			if err != nil {
				return err
			}
			if free, err := m.config.FreeBytes(dir); err == nil && free < missing+image.Size+diskReserve {
				return full()
			}
		}
		err = m.fetchAll(ctx, origin, dir, []updates.Artifact{patch})
		if errors.Is(err, errArtifactMissing) {
			return full()
		}
		if err != nil {
			return err
		}
		if err := m.applyDelta(ctx, decoder, base, path, out, manifest.Version, image, sum); err != nil {
			return err
		}
		return os.Remove(path)
	}
	return full()
}

func hasDelta(manifest updates.Manifest) bool {
	for _, a := range manifest.Artifacts {
		if a.IsPiDelta() {
			return true
		}
	}
	return false
}

func imageDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Discard only the damaged suffix, not the good chunks from previous turns.
func (m *Manager) resumePatch(path, version string, image updates.Artifact, base string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	h, err := updates.ReadPiHeader(f, m.config.Trusted, version, image, base)
	if err != nil {
		return f.Truncate(0)
	}
	offset, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	verified, err := h.VerifyPayload(f)
	if err != nil {
		return f.Truncate(offset + verified)
	}
	return nil
}

func (m *Manager) applyDelta(ctx context.Context, decoder, base, path, out, version string, image updates.Artifact, digest string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h, err := updates.ReadPiHeader(f, m.config.Trusted, version, image, digest)
	if err != nil {
		return permanent("verify Pi delta: %v", err)
	}
	start, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := h.VerifyPayload(f); err != nil {
		return permanent("verify Pi chunks: %v", err)
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return err
	}
	tmp := out + ".rebuilding"
	result, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	defer result.Close()
	cmd := exec.CommandContext(ctx, decoder, "-qdc", "--long=28", "--patch-from="+base)
	cmd.Stdin = f
	stream, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(result, hash), io.LimitReader(stream, image.Size+1))
	stream.Close()
	err = cmd.Wait()
	if copyErr != nil {
		return copyErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("decode Pi patch: %w", err)
	}
	if written != image.Size || hex.EncodeToString(hash.Sum(nil)) != image.SHA256 {
		return permanent("reconstructed AppImage does not match signed release")
	}
	if err := result.Sync(); err != nil {
		return err
	}
	if err := result.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}
