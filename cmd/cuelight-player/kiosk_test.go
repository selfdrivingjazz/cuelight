package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

func TestKioskOffAirOnlyForHealthySchedule(t *testing.T) {
	digest := "schedule"
	report := playerclient.NodeReport{
		PresentationKind: release.PresentationMediaSchedule, DesiredGenerationSeen: 2, ObservedGeneration: 2,
		HealthyReleaseDigest: &digest, RenderingReleaseDigest: &digest,
		CurrentContent: &playerclient.CurrentContent{State: playerclient.ContentStateOffAir, ReleaseDigest: digest, PresentationKind: release.PresentationMediaSchedule},
	}
	if !kioskReady(report) {
		t.Fatal("rejected healthy schedule outside its playback window")
	}
	report.CurrentContent.PresentationKind = release.PresentationWeb
	if kioskReady(report) {
		t.Fatal("accepted off-air web session")
	}
	report.CurrentContent.PresentationKind = release.PresentationMediaSchedule
	report.Conditions = []playerclient.Condition{{Type: "PlaybackHealthy", Status: false}}
	if kioskReady(report) {
		t.Fatal("accepted unhealthy off-air schedule")
	}
}

func TestKioskReassignmentBetweenReportAndConfirmation(t *testing.T) {
	digest := "new"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/player/reports":
			w.WriteHeader(http.StatusAccepted)
		case "/player/assignment":
			w.Header().Set("ETag", `"generation:2"`)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(playerclient.Assignment{ReleaseID: "release", PresentationKind: release.PresentationWeb, DesiredGeneration: 2, ReleaseDigest: digest})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := playerclient.New(playerclient.Config{BaseURL: server.URL, ServerCAPEM: ca})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	path := filepath.Join(t.TempDir(), "health.json")
	c := capabilityController{Client: client, trialHealth: path}
	for _, tc := range []struct {
		generation int64
		digest     string
		confirm    bool
	}{{0, "", false}, {1, digest, false}, {2, "old", false}, {2, digest, true}} {
		report := playerclient.NodeReport{DesiredGenerationSeen: tc.generation, ObservedGeneration: tc.generation}
		if tc.generation != 0 {
			report.RenderingReleaseDigest, report.HealthyReleaseDigest = &tc.digest, &tc.digest
			report.CurrentContent = &playerclient.CurrentContent{State: playerclient.ContentStatePlaying, ReleaseDigest: tc.digest}
		}
		if ok, err := c.Report(context.Background(), report, "kiosk-reassignment-report"); err != nil || !ok {
			t.Fatalf("report acceptance: %v, %v", ok, err)
		}
		if _, err := os.Stat(path); (err == nil) != tc.confirm {
			t.Fatalf("health marker for %+v: %v", tc, err)
		}
	}
}

func TestKioskTrialNeedsHealthyAssignedPlayback(t *testing.T) {
	if !kioskReady(playerclient.NodeReport{}) {
		t.Fatal("unassigned screen cannot confirm a trial")
	}
	digest := "active"
	report := playerclient.NodeReport{
		DesiredGenerationSeen: 2, ObservedGeneration: 1,
		HealthyReleaseDigest: &digest, RenderingReleaseDigest: &digest,
		CurrentContent: &playerclient.CurrentContent{State: playerclient.ContentStatePlaying, ReleaseDigest: digest},
	}
	if kioskReady(report) {
		t.Fatal("confirmed the previous assignment")
	}
	report.ObservedGeneration = 2
	if !kioskReady(report) {
		t.Fatal("healthy playback rejected")
	}
	report.CurrentContent.State = playerclient.ContentStateStale
	if kioskReady(report) {
		t.Fatal("confirmed a stale renderer")
	}
	report.CurrentContent.State = playerclient.ContentStatePlaying
	report.Conditions = []playerclient.Condition{{Type: "SafeMode", Status: true}}
	if kioskReady(report) {
		t.Fatal("confirmed safe mode")
	}
}
