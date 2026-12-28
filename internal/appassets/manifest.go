// Package appassets defines the signed, short-lived file authority of one
// assigned web app. A manifest never authorizes URLs or executable content.
package appassets

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/release"
)

const (
	MaxEnvelopeBytes = 64 << 10
	MaxManagedBytes  = 1 << 20
	MaxManagedAssets = 4096
	PageAssets       = 256
	MaxAssets        = 128
	MaxAssetBytes    = 512 << 20
	MaxPrefetchBytes = 1 << 30
	MaxLifetime      = 6 * time.Hour
	signatureDomain  = "cuelight/app-assets.v1\x00"
)

type Asset struct {
	ID        string `json:"id"`
	SHA256    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
	MIME      string `json:"mime"`
	Priority  int    `json:"priority"`
	Streaming bool   `json:"streaming,omitempty"`
}

type Manifest struct {
	V               int       `json:"v"`
	Node            string    `json:"node"`
	CredentialEpoch string    `json:"credentialEpoch"`
	Generation      int64     `json:"generation"`
	ReleaseDigest   string    `json:"releaseDigest"`
	AppOrigin       string    `json:"appOrigin"`
	Revision        int64     `json:"revision"`
	IssuedAt        time.Time `json:"issuedAt"`
	ExpiresAt       time.Time `json:"expiresAt"`
	Assets          []Asset   `json:"assets"`
}

type Envelope struct {
	Manifest  Manifest `json:"manifest"`
	KeyID     string   `json:"keyId"`
	Signature string   `json:"signature"`
}

var (
	uuid      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hostName  = regexp.MustCompile(`^[a-z0-9.-]+$`)
	errOrigin = errors.New("invalid app origin")
)

// Origin returns the serialized origin of an HTTP(S) app URL. Require ASCII
// hostnames (including punycode) and unambiguous IP literals across Go and web.
func Origin(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || strings.HasSuffix(u.Host, ":") {
		return "", errOrigin
	}
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" || addr.Is4() && strings.HasPrefix(u.Host, "[") {
			return "", errOrigin
		}
		host = addr.String()
		if addr.Is6() {
			host = "[" + host + "]"
		}
	} else {
		if len(host) > 253 || !hostName.MatchString(host) || strings.HasPrefix(u.Host, "[") {
			return "", errOrigin
		}
		// A numeric final label can trigger legacy IPv4 parsing in Chromium.
		name := strings.TrimSuffix(host, ".")
		last := name[strings.LastIndexByte(name, '.')+1:]
		if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") {
			return "", errOrigin
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", errOrigin
		}
		if !(u.Scheme == "https" && n == 443 || u.Scheme == "http" && n == 80) {
			host += ":" + strconv.Itoa(int(n))
		}
	}
	return u.Scheme + "://" + host, nil
}

func AllowedMIME(mime string) bool {
	switch mime {
	case "video/mp4", "video/webm", "audio/mpeg", "audio/mp4", "audio/ogg", "audio/webm", "audio/wav", "audio/aac", "audio/flac",
		"image/jpeg", "image/png", "image/webp", "image/gif", "image/avif":
		return true
	}
	return false
}

func (m Manifest) validate() error {
	if (m.V != 1 && m.V != 2) || !uuid.MatchString(m.Node) || !uuid.MatchString(m.CredentialEpoch) || m.Generation <= 0 || m.Revision <= 0 || release.ValidateDigest(m.ReleaseDigest) != nil {
		return errors.New("invalid app asset binding")
	}
	if origin, err := Origin(m.AppOrigin); err != nil || origin != m.AppOrigin {
		return errOrigin
	}
	if m.IssuedAt.IsZero() || !m.IssuedAt.Before(m.ExpiresAt) || m.ExpiresAt.Sub(m.IssuedAt) > MaxLifetime {
		return errors.New("invalid app asset lifetime")
	}
	count, perFile := MaxAssets, int64(MaxAssetBytes)
	if m.V == 2 {
		// V2 is authority, not admission. The player retains the stable
		// subset fitting both its effective policy and actual disk.
		count, perFile = MaxManagedAssets, 1<<50
	}
	if m.Assets == nil || len(m.Assets) > count {
		return errors.New("invalid app asset list")
	}
	ids := make(map[string]bool, len(m.Assets))
	objects := make(map[string]Asset, len(m.Assets))
	var total int64
	for _, a := range m.Assets {
		if !uuid.MatchString(a.ID) || ids[a.ID] || a.Priority < 0 || a.Priority >= count || (a.Streaming && m.V != 2) || !AllowedMIME(a.MIME) || a.Bytes <= 0 || a.Bytes > perFile || release.ValidateDigest(a.SHA256) != nil {
			return errors.New("invalid or duplicate app asset")
		}
		ids[a.ID] = true
		if prev, ok := objects[a.SHA256]; ok {
			if a.Bytes != prev.Bytes || a.MIME != prev.MIME {
				return errors.New("inconsistent app asset metadata")
			}
			continue
		}
		objects[a.SHA256] = a
		total += a.Bytes
		if m.V == 1 && total > MaxPrefetchBytes {
			return errors.New("app asset byte budget exceeded")
		}
	}
	return nil
}

// Signing preserves list order (the tie-breaker for equal priorities) and
// uses UTC so database session time zones do not affect the wire digest.
func (m Manifest) message() ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	m.IssuedAt, m.ExpiresAt = m.IssuedAt.UTC(), m.ExpiresAt.UTC()
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if m.V == 2 {
		return append([]byte("cuelight/app-assets.v2\x00"), body...), nil
	}
	return append([]byte(signatureDomain), body...), nil
}

func Sign(m Manifest, keyID string, privateKey ed25519.PrivateKey) (Envelope, error) {
	if keyID == "" || len(keyID) > 128 || len(privateKey) != ed25519.PrivateKeySize {
		return Envelope{}, errors.New("invalid app asset publisher key")
	}
	message, err := m.message()
	if err != nil {
		return Envelope{}, err
	}
	sig := ed25519.Sign(privateKey, message)
	return Envelope{Manifest: m, KeyID: keyID, Signature: base64.StdEncoding.EncodeToString(sig)}, nil
}

// Verify authenticates the manifest and checks the half-open validity window.
// The player must also match its active assignment and revision high-water mark.
func Verify(e Envelope, expectedKeyID string, publicKey ed25519.PublicKey, now time.Time) error {
	if e.KeyID == "" || e.KeyID != expectedKeyID || len(publicKey) != ed25519.PublicKeySize {
		return errors.New("unknown app asset publisher")
	}
	if now.Before(e.Manifest.IssuedAt) || !now.Before(e.Manifest.ExpiresAt) {
		return errors.New("app asset manifest outside validity window")
	}
	message, err := e.Manifest.message()
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(e.Signature)
	if err != nil || !ed25519.Verify(publicKey, message, sig) {
		return errors.New("invalid app asset signature")
	}
	return nil
}

func Decode(r io.Reader) (Envelope, error) {
	limit := &io.LimitedReader{R: r, N: MaxManagedBytes + 1}
	dec := json.NewDecoder(limit)
	dec.DisallowUnknownFields()
	var e Envelope
	if err := dec.Decode(&e); err != nil {
		return Envelope{}, err
	}
	if dec.Decode(new(any)) != io.EOF || limit.N == 0 || (e.Manifest.V != 2 && MaxManagedBytes+1-limit.N > MaxEnvelopeBytes) {
		return Envelope{}, errors.New("trailing data or oversized app asset envelope")
	}
	return e, nil
}
