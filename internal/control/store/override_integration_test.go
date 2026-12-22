package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

func TestOnDemand(t *testing.T) {
	repo, db, node, guide, put := remoteGuide(t)
	ctx := t.Context()
	actor := guide.CreatedBy
	base := put("guide-start-0123456789", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"deliveryMode":"stream","remoteInput":true,"showQr":true}`)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(query string, args ...any) {
		t.Helper()
		var ok bool
		if err := db.QueryRow(query, args...).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO node_program_state(node_id,assignment_id,event_epoch,seq,state,seen_at) VALUES($1,$2,$1,1,'{"resumeLabel":"25 First Light","opaque":"private"}',now())`, node, base.ID)
	web, _, err := repo.CreateWebMedia(ctx, media.Mutation{ActorID: actor}, media.Media{ID: "00000000-0000-4000-8000-000000000314", URL: "https://screen.example/board?sig=private", Title: "Board"})
	if err != nil {
		t.Fatal(err)
	}
	service := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
	play := func(g int64, policy ReturnPolicy) assignment.Assignment {
		t.Helper()
		req := PlaybackRequest{Route: "service:test:play", ID: web.ID, Policy: &policy}
		result, err := service.AssignTarget(WithPlayback(ctx, req), assignment.Mutation{ActorID: actor, IdempotencyKey: fmt.Sprintf("play-media-0123456789-%d", g)}, node, assignment.Target{MediaID: web.ID, ExpectedGeneration: &g})
		if err != nil {
			t.Fatal(err)
		}
		return result.Assignment
	}
	current := func(g int64, id string) {
		t.Helper()
		got, ok, err := repo.CurrentAssignment(ctx, node)
		if err != nil || !ok || got.DesiredGeneration != g || got.MediaID != id || !got.RemoteInput || !got.ShowQR || id == guide.ID && (got.ReleaseDigest != base.ReleaseDigest || got.DeliveryMode != "stream") {
			t.Fatalf("current: %+v %v", got, err)
		}
	}
	sessions := remote.Service{Policies: repo, PublicURL: "https://control.example"}
	phone, err := sessions.Create(ctx, node, 1)
	if err != nil {
		t.Fatal(err)
	}
	seconds := int64(604800)
	play(1, ReturnPolicy{ForSeconds: &seconds})
	previous, err := sessions.ReadControls(ctx, phone.ID, phone.Token, "", 0)
	if err != nil || !previous.Override {
		t.Fatal(previous, err)
	}
	check(`SELECT deadline>now()+interval '6 days' FROM node_overrides`)
	second := play(2, ReturnPolicy{})
	if _, ok, err := repo.ClearOverride(ctx, node, 2, "", "expired", ""); err != nil || ok {
		t.Fatal("stale timer restored old content", err)
	}
	current(3, web.ID)
	data, err := repo.NowPlaying(ctx, node)
	if err != nil || !strings.Contains(string(data), "25 First Light") || strings.Contains(string(data), "private") || !strings.Contains(string(data), "until_cleared") || !strings.Contains(string(data), "unknown") {
		t.Fatalf("now playing: %s %v", data, err)
	}
	snap, err := sessions.ReadControls(ctx, phone.ID, phone.Token, "", 0)
	if err != nil || !snap.Override {
		t.Fatal("no return control", err)
	}
	if previous.Revision == snap.Revision {
		t.Fatal("generation did not change revision")
	}
	if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "clear_override", Revision: previous.Revision, ChoiceRevision: previous.ChoiceRevision, Sequence: 1}); !errors.Is(err, remote.ErrStale) {
		t.Fatal("old phone cleared replacement", err)
	}
	current(3, web.ID)
	check(`SELECT count(*)=0 FROM playback_intervals`)
	report := client.NodeReport{EventEpoch: node, Sequence: 1, DesiredGenerationSeen: 3, ObservedGeneration: 3, RenderingReleaseDigest: &second.ReleaseDigest, CurrentContent: &client.CurrentContent{ReleaseDigest: "wrong", State: "playing"}}
	send := func(accepted bool) {
		t.Helper()
		if ok, err := repo.RecordReport(ctx, node, report); err != nil || ok != accepted {
			t.Fatalf("report %d: %v %v", report.Sequence, ok, err)
		}
	}
	send(true)
	check(`SELECT count(*)=0 FROM playback_intervals`)
	report.CurrentContent.ReleaseDigest = second.ReleaseDigest
	send(false)
	check(`SELECT count(*)=0 FROM playback_intervals`)
	report.Sequence++
	send(true)
	report.Sequence++
	send(true)
	check(`SELECT count(*)=1 AND bool_and(ended_at IS NULL AND generation=3 AND request_id=$1 AND requester='operator' AND route='service:test:play') FROM playback_intervals`, web.ID)
	exec(`UPDATE playback_intervals SET last_seen=now()-interval '35 seconds',started_at=now()-interval '35 seconds'`)
	exec(`UPDATE node_report_snapshots SET updated_at=now()-interval '35 seconds'`)
	if out, err := repo.NowPlaying(ctx, node); err != nil || !strings.Contains(string(out), `"playing"`) {
		t.Fatalf("ordinary poll reported as offline: %s %v", out, err)
	}
	report.Sequence++
	report.Conditions = []client.Condition{{Type: "PlaybackHealthy", Reason: "ActiveRendererUnhealthy"}}
	send(true)
	current(3, web.ID)
	check(`SELECT count(*)=1 AND bool_and(ended_at IS NULL AND last_seen-started_at>=interval '35 seconds') FROM playback_intervals`)
	report.Conditions = nil
	exec(`UPDATE playback_intervals SET last_seen=now()-interval '1 minute',started_at=now()-interval '1 minute'`)
	report.Sequence++
	send(true)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE outcome='unknown' AND ended_at=last_seen`)
	for _, key := range []string{"Guide", "ChannelDown", "ChannelNumber:12"} {
		if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "key", Key: key, Sequence: 1, ChoiceRevision: previous.ChoiceRevision}); !errors.Is(err, remote.ErrStale) {
			t.Fatal("delayed phone tune", key, err)
		}
	}
	if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "key", Key: "ChannelNumber:12", ChoiceRevision: snap.ChoiceRevision, Sequence: 1}); err != nil {
		t.Fatal(err)
	}
	current(4, guide.ID)
	cmd, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 4}, nil)
	if err != nil || cmd == nil || cmd.Type != "remote.tune.v1" || !strings.Contains(string(cmd.Payload), "ChannelNumber:12") {
		t.Fatal(cmd, err)
	}
	report.Sequence++
	if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "key", Key: "ChannelNumber:39", ChoiceRevision: cmd.ChoiceRevision, Sequence: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Create(ctx, node, 4); err != nil {
		t.Fatal(err)
	}
	latest, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 4}, nil)
	if err != nil || latest == nil || latest.ID == cmd.ID || !strings.Contains(string(latest.Payload), "ChannelNumber:39") {
		t.Fatal("lost newest tune during startup", latest, err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 4, Seq: 1, State: json.RawMessage(`{"resumeLabel":"39 News"}`), Ack: &client.SignalAck{ID: latest.ID, Result: "accepted"}}, func(context.Context) bool { return true }); err != nil {
		t.Fatal(err)
	}
	app, err := sessions.AppSession(ctx, node)
	if err != nil {
		t.Fatal(err)
	}
	// An ack can beat Cable's initial cursor fetch, which discards its page.
	if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "key", Key: "ChannelNumber:22", ChoiceRevision: latest.ChoiceRevision, Sequence: 3}); err != nil {
		t.Fatal(err)
	}
	page, err := sessions.PollApp(ctx, node, app.ID, 4, 0, 0)
	if err != nil || len(page.Events) != 0 {
		t.Fatal("startup press went to discarded cursor", page, err)
	}
	startup, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 4}, nil)
	if err != nil || startup == nil || !strings.Contains(string(startup.Payload), "ChannelNumber:22") {
		t.Fatal("lost post-ack startup tune", startup, err)
	}
	if _, err := sessions.PollApp(ctx, node, app.ID, 4, 0, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 4, Ack: &client.SignalAck{ID: startup.ID, Result: "accepted"}}, func(context.Context) bool { return true }); err != nil {
		t.Fatal(err)
	}
	// Remote polling can start while the listings request is still blocked.
	if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "key", Key: "ChannelNumber:64", ChoiceRevision: startup.ChoiceRevision, Sequence: 4}); err != nil {
		t.Fatal(err)
	}
	loading, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 4}, nil)
	if err != nil || loading == nil || !strings.Contains(string(loading.Payload), "ChannelNumber:64") {
		t.Fatal("lost tune while lineup was loading", loading, err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 4, Seq: 2, State: json.RawMessage(`{"lineupReady":true}`), Ack: &client.SignalAck{ID: loading.ID, Result: "accepted"}}, func(context.Context) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "key", Key: "ChannelDown", ChoiceRevision: loading.ChoiceRevision, Sequence: 5}); err != nil {
		t.Fatal(err)
	}
	page, err = sessions.PollApp(ctx, node, app.ID, 4, 0, time.Millisecond)
	if err != nil || len(page.Events) != 1 || page.Events[0].Key != "ChannelDown" {
		t.Fatal("ready guide did not regain controls", page, err)
	}
	report.ObservedGeneration = 4
	report.DesiredGenerationSeen = 4
	report.RenderingReleaseDigest = &base.ReleaseDigest
	report.CurrentContent.ReleaseDigest = base.ReleaseDigest
	send(true)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE outcome='played' AND stop_reason='tuned' AND ended_at IS NOT NULL`)
	until := time.Now().Add(2 * time.Hour)
	play(4, ReturnPolicy{UntilTime: &until})
	exec(`UPDATE node_overrides SET deadline=now()-interval '1 second'`)
	restarted, err := New(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.expireOverrides(ctx, ""); err != nil {
		t.Fatal(err)
	}
	current(6, guide.ID)
	play(6, ReturnPolicy{})
	snap, err = sessions.ReadControls(ctx, phone.ID, phone.Token, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "clear_override", Revision: snap.Revision, ChoiceRevision: snap.ChoiceRevision, Sequence: 3}); err != nil {
		t.Fatal(err)
	}
	current(8, guide.ID)
	if _, err := service.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: &ReturnPolicy{}}), assignment.Mutation{ActorID: actor, IdempotencyKey: "too-fast-1234567890"}, node, assignment.Target{MediaID: web.ID}); !errors.Is(err, ErrRateLimited) {
		t.Fatal("rate limit", err)
	}
	exec(`UPDATE playback_requests SET requested_at=now()-interval '1 minute'`)
	play(8, ReturnPolicy{})
	report.Sequence++
	report.DesiredGenerationSeen = 9
	report.Conditions = []client.Condition{{Type: "PlaybackHealthy", Status: true, Reason: "RolledBackToLastKnownGood"}}
	send(true)
	current(10, guide.ID)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE outcome='failed' AND generation=9 AND started_at IS NULL`)
	play(10, ReturnPolicy{ForSeconds: &seconds})
	put("permanent-0123456789", `{"mediaId":"`+web.ID+`","expectedGeneration":11}`)
	if _, ok, err := repo.ClearOverride(ctx, node, 11, actor, "cleared", ""); ok || err != nil {
		t.Fatal("lost permanent assignment", err)
	}
	current(12, web.ID)
	check(`SELECT count(*)=0 FROM node_overrides`)
	exec(`UPDATE media SET app_access=false WHERE id=$1`, guide.ID)
	policy, _, err := repo.CurrentRemotePolicy(ctx, node)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.AdoptOverride(ctx, node, guide.ID, 12, policy.ChoiceRevision); !errors.Is(err, assignment.ErrGenerationConflict) {
		t.Fatal("adopted disabled app", err)
	}
	exec(`UPDATE media SET app_access=true WHERE id IN ($1,$2)`, guide.ID, web.ID)
	// The current release is still a direct page despite the mutable opt-in.
	if err := repo.AdoptOverride(ctx, node, guide.ID, 12, policy.ChoiceRevision); err != nil {
		t.Fatal(err)
	}
	if err := repo.AdoptOverride(ctx, node, web.ID, 12, policy.ChoiceRevision); !errors.Is(err, assignment.ErrGenerationConflict) {
		t.Fatal("different adoption succeeded", err)
	}
	exec(`UPDATE media SET app_access=false WHERE id=$1`, web.ID)
	if err := repo.AdoptOverride(ctx, node, guide.ID, 12, policy.ChoiceRevision); err != nil {
		t.Fatal(err)
	}
	current(12, web.ID)
	if _, ok, err := repo.ClearOverride(ctx, node, 12, actor, "cleared", ""); err != nil || !ok {
		t.Fatal(err)
	}
	current(13, guide.ID)
	exec(`UPDATE media SET title='link https://user:private@host.invalid/item?signature=private#slug' WHERE id=$1`, web.ID)
	play(13, ReturnPolicy{})
	report.Sequence++
	report.DesiredGenerationSeen = 14
	report.ObservedGeneration = 0
	report.RenderingReleaseDigest = nil
	report.Conditions = []client.Condition{{Type: "Rendering", Reason: "PlaybackFailed"}}
	send(true)
	current(15, guide.ID)
	check(`SELECT started_at IS NULL AND title='link https://host.invalid/item' AND outcome='failed' FROM playback_intervals WHERE generation=14`)
	exec(`UPDATE playback_requests SET requested_at=now()-interval '1 minute'`)
	clip := play(15, ReturnPolicy{})
	report = client.NodeReport{EventEpoch: node, Sequence: 50, ObservedGeneration: 16, DesiredGenerationSeen: 16, RenderingReleaseDigest: &clip.ReleaseDigest, CurrentContent: &client.CurrentContent{State: "playing", ReleaseDigest: clip.ReleaseDigest, MediaID: guide.ID}}
	send(true)
	old := time.Now().Add(-time.Minute)
	report.CurrentContent.MediaID = web.ID
	report.ReportedAt = &old
	report.Sequence++
	send(true)
	check(`SELECT count(*)=0 FROM playback_intervals WHERE generation=16`)
	report.ReportedAt = nil
	report.Sequence++
	send(true)
	batch := client.EventBatch{Epoch: node, Events: []client.NodeEvent{{Epoch: node, Sequence: 1, ID: web.ID, Type: "release_failed", Data: map[string]any{"generation": 16}}}}
	if _, err := repo.AppendEvents(ctx, node, batch); err != nil {
		t.Fatal(err)
	}
	current(17, guide.ID)
	check(`SELECT count(*)=1 AND bool_and(started_at IS NOT NULL AND outcome='failed') FROM playback_intervals WHERE generation=16`)
	play(17, ReturnPolicy{ForSeconds: &seconds})
	if _, err := repo.AppendEvents(ctx, node, batch); err != nil {
		t.Fatal(err)
	}
	current(18, web.ID)
	exec(`UPDATE node_overrides SET deadline=now()-interval '1 second'`)
	current(19, guide.ID)
	// Two reconnects racing the deadline worker must restore only once.
	play(19, ReturnPolicy{ForSeconds: &seconds})
	exec(`UPDATE node_overrides SET deadline=now()-interval '1 second'`)
	start := make(chan struct{})
	done := make(chan error, 3)
	for range 2 {
		go func() {
			<-start
			got, ok, err := repo.CurrentAssignment(ctx, node)
			if err == nil && (!ok || got.MediaID != guide.ID || got.DesiredGeneration != 21) {
				err = fmt.Errorf("unexpected return: %+v", got)
			}
			done <- err
		}()
	}
	go func() { <-start; done <- restarted.expireOverrides(ctx, "") }()
	close(start)
	for range 3 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	current(21, guide.ID)
	dead := play(21, ReturnPolicy{})
	report = client.NodeReport{EventEpoch: node, Sequence: 80, DesiredGenerationSeen: 22, ObservedGeneration: 22, RenderingReleaseDigest: &dead.ReleaseDigest, Conditions: []client.Condition{{Type: "PlaybackHealthy", Reason: "ActiveRendererDied"}}}
	send(true)
	current(23, guide.ID)
	check(`SELECT outcome='failed' FROM playback_intervals WHERE generation=22`)
	// An ordinary direct page can fail and recover twice in one generation.
	direct := put("permanent-0234567890", `{"mediaId":"`+web.ID+`","expectedGeneration":23}`)
	for range 2 {
		report = client.NodeReport{EventEpoch: node, Sequence: report.Sequence + 1, DesiredGenerationSeen: 24, ObservedGeneration: 24, RenderingReleaseDigest: &direct.ReleaseDigest, CurrentContent: &client.CurrentContent{ReleaseDigest: direct.ReleaseDigest, State: "playing"}}
		send(true)
		report.Sequence++
		report.ObservedGeneration = 0
		report.RenderingReleaseDigest = nil
		report.Conditions = []client.Condition{{Type: "Rendering", Reason: "PlaybackFailed"}}
		send(true)
		current(24, web.ID)
	}
	check(`SELECT count(*)=2 AND bool_and(ended_at IS NOT NULL AND outcome='failed') FROM playback_intervals WHERE generation=24`)
}

func TestImportSnapshots(t *testing.T) {
	repo, db, node, guide, _ := remoteGuide(t)
	ctx := t.Context()
	for i, tc := range []struct {
		origin media.Origin
		entry  string
	}{{media.Origin{EntryPoint: "editor"}, "editor"}, {media.Origin{EntryPoint: "mcp", Transport: "service:chiba"}, "chiba-generated"}, {media.Origin{EntryPoint: "cli"}, "pleometric"}, {media.Origin{EntryPoint: "mcp-import"}, "mcp-import"}, {media.Origin{EntryPoint: "cli"}, "cli"}, {media.Origin{EntryPoint: "cli"}, "dashboard"}} {
		t.Run(tc.entry, func(t *testing.T) {
			id := func(k int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", 1000+i*10+k) }
			info := media.SourceInfo{EntryPoint: tc.entry, SourceURL: "https://user:private@example.org/tweet/123?sig=private#private", GenerationRef: node}
			origin := info.Apply(media.WithOrigin(ctx, tc.origin))
			mu := media.Mutation{ActorID: guide.CreatedBy, IdempotencyKey: id(0)}
			up, err := repo.CreateUpload(origin, mu, media.Upload{ID: id(1), Name: "original.png", DeclaredLength: 4, MediaType: "image/png", State: media.UploadOpen, CreatedBy: guide.CreatedBy})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repo.AdvanceUpload(ctx, up.ID, 0, 4); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.BeginFinalization(ctx, up.ID, 4); err != nil {
				t.Fatal(err)
			}
			asset, err := repo.CompleteFinalization(ctx, mu, up.ID, media.Artifact{Digest: strings.Repeat("a", 64), Size: 4, MediaType: "image/png", State: media.ArtifactReady}, media.Asset{ID: id(2), Name: "original.png"})
			if err != nil {
				t.Fatal(err)
			}
			m, err := repo.CreateMedia(origin, mu, media.Media{ID: id(3), AssetID: asset.ID, Title: "Original", Playback: media.Playback{Fit: "fit"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`UPDATE media SET title='Edited' WHERE id=$1`, m.ID); err != nil {
				t.Fatal(err)
			}
			var ok bool
			if err := db.QueryRow(`SELECT count(*)=2 AND bool_and(entry_point=$2 AND title IN ('Original','original.png') AND source_url='https://example.org/tweet/123' AND filename='original.png' AND digest=$3 AND requester='operator' AND uploader='operator' AND (generation_ref IS NOT NULL)=($2='chiba-generated')) FROM media_imports WHERE asset_id=$1`, asset.ID, tc.entry, asset.Artifact.Digest).Scan(&ok); err != nil || !ok {
				t.Fatal("incomplete snapshots", err)
			}
		})
	}
	if err := repo.RecordMediaImport(media.WithOrigin(ctx, media.Origin{EntryPoint: "mcp-import"}), guide.ID, guide.CreatedBy); err != nil {
		t.Fatal(err)
	}
	page, err := repo.Imports(ctx, 0)
	var items []map[string]any
	if err != nil || json.Unmarshal(page, &items) != nil || len(items) != 8 || strings.Contains(string(page), "private") || strings.Contains(string(page), "Edited") {
		t.Fatalf("imports: %s %v", page, err)
	}
}
