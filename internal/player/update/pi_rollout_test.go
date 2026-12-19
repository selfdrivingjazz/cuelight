package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/software"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

// In-process HTTPS transport keeps both halves on the same virtual clock.
type mirrorTransport struct {
	handler http.Handler
	bytes   int
	ranges  []string
}

func (m *mirrorTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "saturn.test" {
		return nil, fmt.Errorf("unexpected origin %s", r.URL)
	}
	w := httptest.NewRecorder()
	m.handler.ServeHTTP(w, r)
	m.bytes += w.Body.Len()
	if value := r.Header.Get("Range"); value != "" {
		m.ranges = append(m.ranges, value)
	}
	return w.Result(), nil
}

type mirrorRepository struct {
	software.Repository
	release release
	running map[string]string
}

func (m mirrorRepository) PlayerSoftwareTarget(_ context.Context, node string) (software.PlayerTargetState, error) {
	return software.PlayerTargetState{Method: "desktop", Platform: "linux", Architecture: "arm64", Running: m.running[node], Version: m.release.manifest.Version}, nil
}

func (m mirrorRepository) GetSoftwareRelease(_ context.Context, version string) (software.Release, error) {
	if version != m.release.manifest.Version {
		return software.Release{}, software.ErrNotFound
	}
	return software.Release{Envelope: m.release.envelope}, nil
}

func (m mirrorRepository) SoftwareArtifactReady(_ context.Context, digest string) (bool, error) {
	for _, artifact := range m.release.manifest.Artifacts {
		if artifact.SHA256 == digest {
			return true, nil
		}
	}
	return false, nil
}

func TestPiRollout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key, trusted := testKeys(t)
		image := bytes.Repeat([]byte("AppImage"), 1<<17)
		feed := []byte("files:\n  - url: arm.AppImage\n")
		r := newRelease(t, "1.2.0", key, map[string][]byte{"latest-linux-arm64.yml": feed, "arm.AppImage": image}, func(name string) updates.Artifact {
			return updates.Artifact{Component: updates.ComponentDesktop, OS: "linux", Arch: "arm64", Format: strings.ToLower(filepath.Ext(name)[1:])}
		})
		cas, err := localcas.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range r.manifest.Artifacts {
			if _, err := cas.Put(bytes.NewReader(r.files[a.Name]), a.SHA256); err != nil {
				t.Fatal(err)
			}
		}
		policy, err := software.NewPiRollout("America/Los_Angeles,10:00-11:00")
		if err != nil {
			t.Fatal(err)
		}
		repo := mirrorRepository{release: r, running: map[string]string{}}
		control := &software.Service{Repository: repo, Blobs: cas, PiRollout: policy}
		var node string
		transport := &mirrorTransport{handler: http.StripPrefix("/api/v1", software.NewPlayerHandler(control, func(*http.Request) (string, error) { return node, nil }))}
		makeManager := func() *Manager {
			m, err := NewManager(Config{Kiosk: true, Method: MethodDesktop, RunningVersion: "1.1.0", OS: "linux", Arch: "arm64", Dir: t.TempDir(),
				HTTP: &http.Client{Transport: transport}, ControlURL: "https://saturn.test/api/v1", Trusted: trusted,
				Handoff: func(context.Context, string, string) error { return nil }})
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		ctx := t.Context()
		seed := httptest.NewRecorder()
		software.NewPublicHandler(control).ServeHTTP(seed, httptest.NewRequest("GET", "/updates/1.2.0/cuelight-release.json", nil))
		if seed.Code != http.StatusOK || !bytes.Equal(seed.Body.Bytes(), r.envelope) {
			t.Fatalf("missing or altered signed seed envelope: HTTP %d", seed.Code)
		}

		// Without the policy, every Pi polling at once can fetch immediately.
		control.PiRollout = nil
		baseline := time.Now()
		for _, id := range []string{"a", "b", "c", "d"} {
			node = id
			target, _, err := control.PlayerTarget(ctx, node)
			if err != nil || target == nil {
				t.Fatalf("no baseline target: %v", err)
			}
			m := makeManager()
			m.Offer(target)
			if err := m.process(ctx, *target); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("unpaced: %d bytes, %v imposed delay", transport.bytes, time.Since(baseline))
		control.PiRollout = policy
		poll := func(want string) {
			for _, id := range []string{"a", "b", "c", "d"} {
				offer, _, err := control.PlayerTarget(ctx, id)
				if err != nil || (offer != nil) != (id == want) {
					t.Fatalf("%s: expected slot %q, got %s = %+v (%v)", time.Now(), want, id, offer, err)
				}
			}
		}
		// synctest starts at midnight UTC on Jan 1. Pacific is UTC-8.
		time.Sleep(18*time.Hour - time.Second)
		poll("")
		time.Sleep(time.Second)
		start := time.Now()
		for _, id := range []string{"a", "b", "c", "d"} {
			node = id
			poll(id)
			m := makeManager()
			target, _, err := control.PlayerTarget(ctx, node)
			if err != nil || target == nil {
				t.Fatalf("lost offer: %v", err)
			}
			m.Offer(target)
			before, began := transport.bytes, time.Now()
			if err := m.process(ctx, *target); err != nil {
				t.Fatal(err)
			}
			if _, err := VerifyKioskRequest(m.config.Dir, trusted, "arm64", "1.1.0"); err != nil {
				t.Fatal(err)
			}
			n := transport.bytes - before
			minimum := time.Duration(n-32768) * time.Second / 524288
			if n != len(image)+len(feed)+len(r.envelope) || time.Since(began) < minimum {
				t.Fatalf("unexpected traffic: %d bytes in %v", n, time.Since(began))
			}
			t.Logf("%s start +%v: %d bytes in %v", node, began.Sub(start), n, time.Since(began))
			repo.running[id] = target.Version
			for range 3 {
				time.Sleep(30 * time.Second)
				poll("")
			}
			time.Sleep(30 * time.Second)
		}
		// A fifth player reaches its cutoff mid-transfer. The next day's
		// attempt must retrieve only the missing suffix and pass verification.
		node = "late"
		time.Sleep(57*time.Minute - time.Second - time.Since(start))
		m := makeManager()
		target, _, err := control.PlayerTarget(ctx, node)
		if err != nil || target == nil {
			t.Fatalf("no late slot: %v", err)
		}
		m.Offer(target)
		if err := m.process(ctx, *target); !errors.Is(err, errDeferred) {
			t.Fatalf("expected a planned pause at the trial reserve: %v", err)
		}
		part, err := os.Stat(filepath.Join(m.config.Dir, target.Version, "arm.AppImage.partial"))
		if err != nil || part.Size() <= 0 || part.Size() >= int64(len(image)) {
			t.Fatalf("expected prefix on disk, got %v (%v)", part, err)
		}
		time.Sleep(5 * time.Minute)
		if offered, _, err := control.PlayerTarget(ctx, node); err != nil || offered != nil {
			t.Fatalf("off-window offer: %v, %v", offered, err)
		}
		if err := m.process(ctx, *target); !errors.Is(err, errDeferred) {
			t.Fatalf("cached assignment bypassed the window: %v", err)
		}
		time.Sleep(24*time.Hour - time.Since(start))
		target, _, err = control.PlayerTarget(ctx, node)
		if err != nil || target == nil {
			t.Fatalf("lost next-day slot: %v", err)
		}
		before := transport.bytes
		if err := m.process(ctx, *target); err != nil {
			t.Fatal(err)
		}
		if len(transport.ranges) != 1 || transport.ranges[0] != fmt.Sprintf("bytes=%d-", part.Size()) || transport.bytes-before != len(r.envelope)+len(image)-int(part.Size()) {
			t.Fatalf("wrong resume: prefix %d, requests %v, bytes %d", part.Size(), transport.ranges, transport.bytes-before)
		}
		t.Logf("resumed %v, transferred %d bytes including manifest", transport.ranges, transport.bytes-before)
	})
}
