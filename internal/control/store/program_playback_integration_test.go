package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/page"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

func TestAppProgramHistory(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	base := put("program-history-0001", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	const clip = "b9cdbe86-8ecb-4743-a33c-9fa754a2c891"
	const other = "7585bb8e-a0dc-4068-9344-a83b97be8a29"
	const signal = "827f8d22-4a54-4bbb-9a5f-03ab647e3836"
	if _, _, err := repo.CreateWebMedia(ctx, media.Mutation{ActorID: app.CreatedBy}, media.Media{ID: clip, Title: "Direct", URL: "https://example.org/film"}); err != nil {
		t.Fatal(err)
	}
	service := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
	assign := func(node, id string, generation int64) assignment.Assignment {
		t.Helper()
		v, err := service.AssignTarget(ctx, assignment.Mutation{ActorID: app.CreatedBy, IdempotencyKey: "assign-history-" + node + id}, node, assignment.Target{MediaID: id, ExpectedGeneration: &generation})
		if err != nil {
			t.Fatal(err)
		}
		return v.Assignment
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(query string, args ...any) {
		t.Helper()
		var ok bool
		if err := db.QueryRowContext(ctx, query, args...).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: %v", query, err)
		}
	}
	picture := func(state, channel, title string, lap int) string {
		return fmt.Sprintf(`{"state":%q,"channel":{"number":25,"id":%q,"name":"First Light"},"program":%q,"programId":"loop:%d","mediaId":"%s","opaque":"private"}`, state, channel, title, lap, clip)
	}
	accepted := func(context.Context) bool { return true }
	report := func(screen string, seq int64, state string) {
		t.Helper()
		if _, err := repo.ExchangeSignals(ctx, screen, app.ID, signals.Exchange{Generation: 1, Seq: seq, State: json.RawMessage(state)}, accepted); err != nil {
			t.Fatal(err)
		}
	}
	host := client.NodeReport{EventEpoch: node, Sequence: 1, DesiredGenerationSeen: 1, ObservedGeneration: 1, RenderingReleaseDigest: &base.ReleaseDigest, CurrentContent: &client.CurrentContent{State: "playing", ReleaseDigest: base.ReleaseDigest}}
	send := func() {
		t.Helper()
		if ok, err := repo.RecordReport(ctx, node, host); err != nil || !ok {
			t.Fatal(ok, err)
		}
		host.Sequence++
	}
	send()
	report(node, 1, `{"state":"guide","resumeLabel":"25 First Light"}`)
	report(node, 2, picture("opening", "a", "Reel", 1))
	report(node, 3, `{"state":"playing","mediaId":"not-a-uuid"}`)
	first := picture("playing", "a", "Reel", 1)
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1, Seq: 4, State: json.RawMessage(first)}, func(context.Context) bool { return false }); !errors.Is(err, appaccess.ErrUnauthorized) {
		t.Fatal(err)
	}
	check(`SELECT count(*)=0 FROM playback_intervals`)
	exec(`INSERT INTO node_signals(node_id,assignment_id,event_epoch,id,type,payload,expires_at)
 VALUES($1,$2,$1,$3,'station.select','{}',now()+interval '45 seconds')`, node, base.ID, signal)
	exec(`INSERT INTO audit_events(id,actor_id,action,result,correlation_id) VALUES(gen_random_uuid(),$1,'mcp.node_signal',jsonb_build_object('outcome','ok','signalId',$2::text,'origin','bridge'),gen_random_uuid())`, app.CreatedBy, signal)
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1, Seq: 4, State: json.RawMessage(first), CausedBy: signal, Ack: &client.SignalAck{ID: signal, Result: "accepted"}}, accepted); err != nil {
		t.Fatal(err)
	}
	report(node, 3, `{"state":"error"}`)
	report(node, 4, picture("playing", "b", "Stale", 99))
	send()
	host.CurrentContent = nil
	send()
	for i := 2; i <= 6; i++ {
		report(node, int64(2*i+1), picture("opening", "a", "Reel", i))
		report(node, int64(2*i+2), picture("playing", "a", "Reel", i))
	}
	check(`SELECT count(*)=1 AND bool_and(app_program AND ended_at IS NULL AND title='Reel' AND channel_label='25 First Light' AND media_id=$1 AND last_seen>started_at AND requester='operator') FROM playback_intervals`, clip)
	exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Second screen','active',$1)`, other)
	assign(other, app.ID, 0)
	report(other, 1, picture("playing", "a", "Offset", 5))
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1, Seq: 15, State: json.RawMessage(picture("playing", "b", "Reel", 7)), CausedBy: signal}, accepted); err != nil {
		t.Fatal(err)
	}
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND stop_reason='channel_changed' AND ended_at IS NOT NULL`, node)
	report(node, 16, `{"state":"playing","channel":{"number":25,"id":"b","name":"First Light"},"program":"See https://bob:private@host.invalid/news?sig=private"}`)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND stop_reason='program_changed' AND requester IS NULL`, node)
	report(node, 17, `{"state":"guide"}`)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND media_id IS NULL AND title='See https://host.invalid/news' AND stop_reason='app_idle'`, node)
	report(node, 18, first)
	exec(`UPDATE playback_intervals SET started_at=now()-interval '12min',last_seen=now()-interval '11min' WHERE node_id=$1 AND ended_at IS NULL`, node)
	report(node, 19, first)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE stop_reason='observation_gap' AND ended_at=last_seen AND outcome='unknown'`)
	report(node, 20, picture("error", "a", "Reel", 1))
	check(`SELECT count(*)=1 FROM playback_intervals WHERE outcome='failed' AND stop_reason='app_error'`)
	report(node, 21, first)
	report(node, 22, `{"slide":7}`)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE stop_reason='unknown' AND ended_at=last_seen`)
	report(node, 23, first)
	direct := assign(node, clip, 1)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND app_program AND ended_at IS NULL`, node)
	host.ObservedGeneration, host.DesiredGenerationSeen = 2, 2
	host.RenderingReleaseDigest = &direct.ReleaseDigest
	host.CurrentContent = &client.CurrentContent{ReleaseDigest: direct.ReleaseDigest, State: "playing", MediaID: clip}
	send()
	if _, err := repo.ExchangeSignals(ctx, node, "", signals.Exchange{Generation: 2, Seq: 24, State: json.RawMessage(first)}, accepted); err != nil {
		t.Fatal(err)
	}
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND app_program AND stop_reason='reassigned'`, node)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND NOT app_program AND title='Direct' AND ended_at IS NULL`, node)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND title='Offset' AND ended_at IS NULL`, other)
	// An app returning after a direct play can report before the host. A
	// delayed report for the direct generation must not resurrect it.
	restored := assign(node, app.ID, 2)
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: restored.DesiredGeneration, Seq: 1, State: json.RawMessage(`{"state":"playing","program":"Return"}`)}, accepted); err != nil {
		t.Fatal(err)
	}
	send()
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND title='Return' AND ended_at IS NULL`, node)
	check(`SELECT count(*)=1 FROM playback_intervals WHERE node_id=$1 AND title='Direct' AND stop_reason='reassigned'`, node)

	// Include intervals straddling the requested date. Use exact ties to
	// exercise the secondary sort key and keep cursors bound to all filters.
	exec(`UPDATE playback_intervals SET started_at='2026-12-24 23:59Z',last_seen='2026-12-25 00:10Z',ended_at='2026-12-25 00:10Z' WHERE title IN ('Direct','Offset')`)
	q := page.PageRequest{Limit: 1, Filters: map[string]string{"mediaId": clip, "from": "2026-12-25T00:00:00Z", "until": "2026-12-26T00:00:00Z"}}
	exec(`UPDATE playback_intervals SET started_at='2026-12-24 13:00Z',last_seen='2026-12-24 23:59:55Z',ended_at='2026-12-25 00:00Z' WHERE title NOT IN ('Direct','Offset')`)
	for i, want := range []string{"Direct", "Offset"} {
		got, err := repo.PlaybackHistory(ctx, q)
		if err != nil || len(got.Items) != 1 || !strings.Contains(string(got.Items[0]), want) || strings.Contains(string(got.Items[0]), "private") || got.Page.HasMore != (i == 0) {
			t.Fatalf("wanted %s, got %s %+v %v", want, got.Items, got.Page, err)
		}
		if i == 0 {
			q.Cursor = *got.Page.NextCursor
			q.Filters["nodeId"] = node
			if _, err := repo.PlaybackHistory(ctx, q); !errors.Is(err, page.ErrCursorInvalid) {
				t.Fatal("cross-filter cursor", err)
			}
			delete(q.Filters, "nodeId")
		}
	}
	got, err := repo.PlaybackHistory(ctx, page.PageRequest{Filters: map[string]string{"nodeId": node, "mediaId": clip}})
	if err != nil || len(got.Items) != 7 || !strings.Contains(string(got.Items[0]), `"direct"`) || !strings.Contains(string(got.Items[1]), `"app"`) {
		t.Fatalf("combined history: %s %v", got.Items, err)
	}
}
