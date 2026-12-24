package updates

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// A CPB is a big-endian uint32 length, that many JSON bytes, the detached
// signature and the compressed payload. No archive parser sees unsigned data.
const (
	PiSetupName   = "pi-setup.cpb"
	PiDeltaPrefix = "pi-delta-"
	PiChunkSize   = 1 << 20
	piContext     = "cuelight-pi-bundle-v1\n"
	maxPiHeader   = 64 << 10
	maxPiPayload  = 512 << 20
)

// IsPiDelta identifies an optional patch, never an installer required by the feed.
func (a Artifact) IsPiDelta() bool {
	base, ok := strings.CutPrefix(a.Format, PiDeltaPrefix)
	return ok && a.Component == ComponentDesktop && a.OS == "linux" && a.Arch == "arm64" && validDigest(base)
}

// PiHeader binds a standalone setup or a patch to one signed arm64 image.
// For a patch Base is the full SHA-256 of the previous AppImage.
type PiHeader struct {
	KeyID        string   `json:"keyId"`
	Kind         string   `json:"kind"`
	Version      string   `json:"version"`
	Platform     string   `json:"platform"`
	Base         string   `json:"base,omitempty"`
	Target       string   `json:"target"`
	TargetSize   int64    `json:"targetSize"`
	UnpackedSize int64    `json:"unpackedSize,omitempty"`
	RuntimeSize  int64    `json:"runtimeSize,omitempty"`
	Size         int64    `json:"size"`
	Chunks       []string `json:"chunks"`
}

func (h PiHeader) validate() error {
	if h.Platform != "linux-arm64" || h.KeyID == "" || h.TargetSize <= 0 || h.TargetSize > maxPiPayload || h.Size <= 0 || h.Size > maxPiPayload || int64(len(h.Chunks)) != (h.Size+PiChunkSize-1)/PiChunkSize {
		return errors.New("invalid Pi bundle dimensions")
	}
	if h.Kind == "setup" && (h.UnpackedSize < h.TargetSize || h.UnpackedSize > maxPiPayload || h.RuntimeSize <= 0) {
		return errors.New("invalid Pi setup installation sizes")
	}
	if _, err := ParseVersion(h.Version); err != nil {
		return err
	}
	if !(h.Kind == "setup" && h.Base == "" || h.Kind == "delta" && validDigest(h.Base)) || !validDigest(h.Target) {
		return errors.New("invalid Pi bundle target or base")
	}
	for _, digest := range h.Chunks {
		if !validDigest(digest) {
			return errors.New("invalid Pi bundle chunk digest")
		}
	}
	return nil
}

func validDigest(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

// WritePiHeader signs the header only; the caller appends the payload.
func WritePiHeader(w io.Writer, h PiHeader, key ed25519.PrivateKey) error {
	if err := h.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if len(data) > maxPiHeader {
		return errors.New("Pi bundle header too large")
	}
	if err := binary.Write(w, binary.BigEndian, uint32(len(data))); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	_, err = w.Write(ed25519.Sign(key, append([]byte(piContext), data...)))
	return err
}

// ReadPiHeader leaves r on the first payload byte. The expected image must
// come from an independently verified release, never from the bundle.
func ReadPiHeader(r io.Reader, keys map[string]ed25519.PublicKey, version string, image Artifact, base string) (PiHeader, error) {
	var size uint32
	var h PiHeader
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return h, err
	}
	if size == 0 || size > maxPiHeader {
		return h, errors.New("invalid Pi header length")
	}
	data := make([]byte, size)
	var sig [ed25519.SignatureSize]byte
	if _, err := io.ReadFull(r, data); err != nil {
		return h, err
	}
	if _, err := io.ReadFull(r, sig[:]); err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	key, ok := keys[h.KeyID]
	if !ok || !ed25519.Verify(key, append([]byte(piContext), data...), sig[:]) {
		return h, errors.New("untrusted Pi bundle signature")
	}
	if err := h.validate(); err != nil {
		return h, err
	}
	if h.Version != version || h.Target != image.SHA256 || h.TargetSize != image.Size || h.Base != base || image.Arch != "arm64" || image.OS != "linux" || image.Format != "appimage" || image.Component != ComponentDesktop {
		return h, errors.New("Pi bundle does not match signed release")
	}
	return h, nil
}

// VerifyPayload returns the verified prefix length, including on interruption.
func (h PiHeader) VerifyPayload(r io.Reader) (int64, error) {
	var verified int64
	hash := sha256.New()
	for i, expected := range h.Chunks {
		hash.Reset()
		n, err := io.CopyN(hash, r, min(int64(PiChunkSize), h.Size-verified))
		if err != nil {
			return verified, err
		}
		if hex.EncodeToString(hash.Sum(nil)) != expected {
			return verified, fmt.Errorf("Pi bundle chunk %d mismatch", i)
		}
		verified += n
	}
	var extra [1]byte
	if _, err := io.ReadFull(r, extra[:]); err != io.EOF {
		return verified, errors.New("unexpected data after Pi bundle")
	}
	return verified, nil
}
