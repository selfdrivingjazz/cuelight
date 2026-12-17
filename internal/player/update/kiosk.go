package update

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/updates"
)

// KioskImage is the active player's authenticated selection for the launcher.
type KioskImage struct {
	Version string           `json:"version"`
	Image   updates.Artifact `json:"image"`
}

// VerifyKioskRequest rechecks the persisted envelope against the active
// binary's keys, architecture and version, not the staging process's state.
func VerifyKioskRequest(dir string, trusted map[string]ed25519.PublicKey, arch, running string) (KioskImage, error) {
	file, err := os.Open(filepath.Join(dir, RequestFileName))
	if err != nil {
		return KioskImage{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxEnvelopeBytes+1))
	if err != nil {
		return KioskImage{}, err
	}
	if len(data) > maxEnvelopeBytes {
		return KioskImage{}, errors.New("oversized kiosk update request")
	}
	envelope, err := updates.ParseEnvelope(data)
	if err != nil {
		return KioskImage{}, err
	}
	manifest, err := envelope.Verify(trusted)
	if err != nil {
		return KioskImage{}, err
	}
	if order, err := updates.CompareVersions(manifest.Version, running); err != nil || order <= 0 {
		return KioskImage{}, fmt.Errorf("release %s is not newer than %s", manifest.Version, running)
	}
	image, ok := manifest.Find(updates.ComponentDesktop, "linux", arch, "appimage")
	if !ok {
		return KioskImage{}, fmt.Errorf("no signed Linux AppImage for %s", arch)
	}
	if err := checkKioskFailure(dir, manifest.Version); err != nil {
		return KioskImage{}, err
	}
	return KioskImage{Version: manifest.Version, Image: image}, nil
}

// Both names suppress retry. Only pending records need delivery to control.
func pendingPath(dir, version string) string {
	return filepath.Join(dir, "pending-"+version+".json")
}

func checkKioskFailure(dir, version string) error {
	for _, path := range []string{pendingPath(dir, version), failedRecordPath(dir, version)} {
		if _, err := os.Stat(path); err == nil {
			return errAlreadyFailed
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (m *Manager) loadPendingFailures() {
	entries, err := os.ReadDir(m.config.Dir)
	if err != nil && !os.IsNotExist(err) {
		m.config.Logf("read pending kiosk failures: %v", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "pending-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(m.config.Dir, entry.Name())
		document, err := os.ReadFile(path)
		var result Result
		if err != nil || json.Unmarshal(document, &result) != nil || result.Status != StatusFailed || path != pendingPath(m.config.Dir, result.Version) {
			m.config.Logf("invalid kiosk failure record: %s", path)
			continue
		}
		m.config.Logf("software update %s failed to apply: %s", result.Version, result.Error)
		m.emit(EventFailed, map[string]any{"version": result.Version, "error": result.Error})
	}
}

// EventsAcknowledged retires only failures in the acknowledged prefix.
func (m *Manager) EventsAcknowledged(events []playerclient.NodeEvent) {
	if !m.config.Kiosk {
		return
	}
	for _, event := range events {
		if event.Type != EventFailed {
			continue
		}
		version, _ := event.Data["version"].(string)
		if _, err := updates.ParseVersion(version); err != nil {
			continue
		}
		if err := os.Rename(pendingPath(m.config.Dir, version), failedRecordPath(m.config.Dir, version)); err != nil && !os.IsNotExist(err) {
			m.config.Logf("acknowledge kiosk failure: %v", err)
		}
	}
}
