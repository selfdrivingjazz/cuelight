package main

import (
	"testing"

	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
)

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
