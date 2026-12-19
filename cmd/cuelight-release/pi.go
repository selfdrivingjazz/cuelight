package main

import (
	"crypto/ed25519"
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

func piDeltas(dir, bases, version, id string, key ed25519.PrivateKey, log io.Writer) error {
	entries, err := os.ReadDir(bases)
	if err != nil {
		return err
	}
	image := filepath.Join(dir, "Cuelight-"+version+"-linux-arm64.AppImage")
	size, target, err := hashFile(image)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		base := filepath.Join(bases, entry.Name())
		doc, err := os.ReadFile(filepath.Join(base, updates.ManifestFileName))
		if err != nil {
			return err
		}
		env, err := updates.ParseEnvelope(doc)
		if err != nil {
			return err
		}
		previous, err := env.Verify(updates.TrustedKeys())
		if err != nil {
			return err
		}
		order, err := updates.CompareVersions(previous.Version, version)
		if err != nil {
			return err
		}
		if order >= 0 || previous.Channel != updates.ChannelStable {
			continue
		}
		a, ok := previous.Find(updates.ComponentDesktop, "linux", "arm64", "appimage")
		if !ok {
			continue
		}
		path := filepath.Join(base, a.Name)
		n, sum, err := hashFile(path)
		if err != nil {
			return err
		}
		if n != a.Size || sum != a.SHA256 {
			return errors.New("Pi patch base does not match previous release")
		}
		header := updates.PiHeader{KeyID: id, Kind: "delta", Version: version, Platform: "linux-arm64", Base: sum, Target: target, TargetSize: size}
		name := filepath.Join(dir, updates.PiDeltaPrefix+sum+".cpb")
		if err := makeDelta(path, image, name, header, key, log); err != nil {
			return err
		}
	}
	return nil
}

func makeDelta(base, target, name string, header updates.PiHeader, key ed25519.PrivateKey, log io.Writer) error {
	patch, err := os.CreateTemp("", "pi-patch-*")
	if err != nil {
		return err
	}
	defer os.Remove(patch.Name())
	defer patch.Close()
	cmd := exec.Command("zstd", "-q", "-19", "--long=28", "--patch-from="+base, "-c", target)
	cmd.Stdout, cmd.Stderr = patch, log
	cmd.Env = withoutSigningKey()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("create Pi delta: %w", err)
	}
	if _, err := patch.Seek(0, io.SeekStart); err != nil {
		return err
	}
	hash := sha256.New()
	for {
		hash.Reset()
		n, err := io.CopyN(hash, patch, updates.PiChunkSize)
		if err != nil && err != io.EOF {
			return err
		}
		if n == 0 {
			break
		}
		header.Chunks = append(header.Chunks, hex.EncodeToString(hash.Sum(nil)))
		header.Size += n
	}
	if header.Size >= header.TargetSize*9/10 {
		fmt.Fprintf(log, "omitting low-saving Pi delta from %s\n", header.Base)
		return nil
	}
	// Do not sign a delta without reconstructing the exact final image.
	cmd = exec.Command("zstd", "-qdc", "--long=28", "--patch-from="+base, patch.Name())
	hash.Reset()
	cmd.Stdout, cmd.Stderr, cmd.Env = hash, log, withoutSigningKey()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("check Pi delta: %w", err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != header.Target {
		return errors.New("Pi delta reconstructed the wrong target")
	}
	out, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := updates.WritePiHeader(out, header, key); err != nil {
		return err
	}
	_, err = io.Copy(out, io.NewSectionReader(patch, 0, header.Size))
	if err != nil {
		return err
	}
	return out.Sync()
}

func withoutSigningKey() []string {
	env := os.Environ()
	out := env[:0]
	for _, v := range env {
		if !strings.HasPrefix(v, "CUELIGHT_RELEASE_SIGNING_KEY=") {
			out = append(out, v)
		}
	}
	return out
}
