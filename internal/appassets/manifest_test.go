package appassets

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func fixture() Manifest {
	start := time.Date(2026, 12, 17, 12, 0, 0, 0, time.FixedZone("PST", -8*3600))
	return Manifest{
		V: 1, Node: "065b9bff-01f1-4b09-bb21-c6888214a3f2", CredentialEpoch: "d78bb382-ab06-470a-9492-b9e112996729",
		Generation: 3, ReleaseDigest: strings.Repeat("a", 64), Revision: 8, AppOrigin: "https://app.example",
		IssuedAt: start, ExpiresAt: start.Add(MaxLifetime),
		Assets: []Asset{{ID: "14e5e556-9f92-4477-a751-f86424f641b0", SHA256: strings.Repeat("b", 64), Bytes: MaxAssetBytes, MIME: "video/mp4"}},
	}
}

func TestManifestAuthenticatesBindingAndWindow(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	m := fixture()
	e, err := Sign(m, "publisher", key)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	verify := func(now time.Time) error { return Verify(got, "publisher", key.Public().(ed25519.PublicKey), now) }
	got.Manifest.IssuedAt = m.IssuedAt.UTC()
	if err := verify(m.IssuedAt); err != nil {
		t.Fatal(err)
	}
	if verify(m.IssuedAt.Add(-time.Nanosecond)) == nil || verify(m.ExpiresAt) == nil {
		t.Fatal("accepted outside signed interval")
	}
	got.Manifest.Generation++
	if verify(m.IssuedAt) == nil {
		t.Fatal("accepted an altered assignment")
	}
	got.Manifest.Generation--
	got.Manifest.Assets[0].SHA256 = strings.Repeat("c", 64)
	if verify(m.IssuedAt) == nil {
		t.Fatal("accepted a substituted file")
	}
	for _, extra := range []string{`{}`, strings.Repeat(" ", MaxEnvelopeBytes)} {
		if _, err := Decode(bytes.NewReader(append(body, extra...))); err == nil {
			t.Fatal("accepted trailing data beyond one bounded envelope")
		}
	}
}

func TestManifestBudgetDeduplicatesBytesNotAuthority(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	m := fixture()
	a := m.Assets[0]
	a.ID = "a601a8a7-2333-4f31-82f7-bec5ccc34456"
	m.Assets = append(m.Assets, a)
	a.ID = "bfc6667c-68a1-40b8-bf8f-b09bf63b0be8"
	a.SHA256 = strings.Repeat("d", 64)
	m.Assets = append(m.Assets, a)
	if _, err := Sign(m, "p", key); err != nil {
		t.Fatal("alias charged twice:", err)
	}
	for _, mutate := range []func(*Asset){
		func(a *Asset) { a.SHA256 = strings.Repeat("e", 64) },
		func(a *Asset) { a.Bytes-- },
		func(a *Asset) { a.ID = m.Assets[0].ID },
		func(a *Asset) { a.MIME = "image/svg+xml" },
	} {
		alias := m.Assets[1]
		mutate(&m.Assets[1])
		if _, err := Sign(m, "p", key); err == nil {
			t.Fatalf("signed invalid entry: %+v", m.Assets[1])
		}
		m.Assets[1] = alias
	}
	m.Assets = []Asset{}
	if _, err := Sign(m, "p", key); err != nil {
		t.Fatal("cannot withdraw assets:", err)
	}
}

func TestAppOriginMatchesBrowser(t *testing.T) {
	for raw, want := range map[string]string{
		"https://A.Example:443/guide?deployment=one": "https://a.example",
		"http://127.0.0.1:04200/":                    "http://127.0.0.1:4200",
		"http://[::1]:80/":                           "http://[::1]",
	} {
		if got, err := Origin(raw); got != want || err != nil {
			t.Errorf("%s: %s, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"https://username@app.test", "http://127.1", "file:///tmp", "https://x:99999/", "https://app.test\\@another.test/"} {
		if _, err := Origin(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}
