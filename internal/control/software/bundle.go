package software

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

func (i *Importer) verifyPi(r io.Reader, base string) error {
	for _, a := range i.byName {
		if a.Component != updates.ComponentDesktop || a.OS != "linux" || a.Arch != "arm64" || a.Format != "appimage" {
			continue
		}
		h, err := updates.ReadPiHeader(r, i.service.trusted(), i.Version(), a, base)
		if err != nil {
			return err
		}
		_, err = h.VerifyPayload(r)
		return err
	}
	return errors.New("no signed arm64 AppImage")
}

func (i *Importer) verifyDelta(a updates.Artifact) error {
	base := strings.TrimPrefix(a.Format, updates.PiDeltaPrefix)
	if base == "" {
		return errors.New("missing delta base")
	}
	f, err := i.service.Blobs.Open(a.SHA256)
	if err != nil {
		return err
	}
	defer f.Close()
	return i.verifyPi(f, base)
}

// Site setup is signed after publication. Keep it outside the public release
// manifest and outside media CAS, in the backed-up controller data directory.
func (i *Importer) importSetup(dir string) (bool, error) {
	src, err := os.Open(filepath.Join(dir, updates.PiSetupName))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer src.Close()
	root := i.service.PiSetupDir
	if root == "" || i.release.Channel != updates.ChannelStable {
		return false, errors.New("Pi setup requires a stable release and configured storage")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(root, ".setup-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := i.verifyPi(io.TeeReader(src, f), ""); err != nil {
		return false, fmt.Errorf("reject %s: %w", updates.PiSetupName, err)
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(f.Name(), filepath.Join(root, i.Version()+".cpb")); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) openSetup(ctx context.Context, version string) (*os.File, Artifact, error) {
	if _, err := updates.ParseVersion(version); err != nil || s.PiSetupDir == "" {
		return nil, Artifact{}, ErrNotFound
	}
	release, err := s.Release(ctx, version)
	if err != nil {
		return nil, Artifact{}, err
	}
	image, ok := findReady(release, updates.ComponentDesktop, "linux", "arm64", "appimage")
	if !ok {
		return nil, Artifact{}, ErrNotFound
	}
	file, err := os.Open(filepath.Join(s.PiSetupDir, version+".cpb"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, Artifact{}, ErrNotFound
	}
	if err != nil {
		return nil, Artifact{}, err
	}
	// The signed header commits to every payload byte. Hash it for a cheap
	// strong ETag even when a later installation profile replaces this one.
	hash := sha256.New()
	_, err = updates.ReadPiHeader(io.TeeReader(file, hash), s.trusted(), version, image.Artifact, "")
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		file.Close()
		return nil, Artifact{}, err
	}
	return file, Artifact{Ready: true, Artifact: updates.Artifact{Name: updates.PiSetupName, OS: "linux", Arch: "arm64", Format: "pi-setup", SHA256: hex.EncodeToString(hash.Sum(nil))}}, nil
}
