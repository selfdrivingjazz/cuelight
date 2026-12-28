package store

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/page"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
)

func TestProgramContinuity(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	put("history-continuity-0001", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	apps := &appaccess.Service{Repository: repo}
	launch := func() appaccess.Token {
		t.Helper()
		token, err := apps.Mint(ctx, node, app.ID)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	token := launch()
	var seq int64
	report := func(name string) {
		t.Helper()
		seq++
		state := fmt.Sprintf(`{"state":"playing","program":%q,"programId":"lap:%d"}`, name, seq)
		if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1, Seq: seq, State: json.RawMessage(state)}, signalBearer(apps, token.Token)); err != nil {
			t.Fatal(err)
		}
	}
	gap := func(seconds int) {
		t.Helper()
		if _, err := db.Exec(`UPDATE playback_intervals SET started_at=started_at-$1*interval '1 second',last_seen=last_seen-$1*interval '1 second' WHERE ended_at IS NULL`, seconds); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE node_program_state SET seen_at=seen_at-$1*interval '1 second'`, seconds); err != nil {
			t.Fatal(err)
		}
		if err := repo.expirePlayback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	type item struct {
		Title, Outcome, StopReason string
		EndedAt                    *time.Time
		LastSeen                   time.Time
		GapCount                   int
		GapSeconds                 float64
	}
	read := func(n int) []item {
		t.Helper()
		p, err := repo.PlaybackHistory(ctx, page.PageRequest{Filters: map[string]string{"nodeId": node}})
		if err != nil || len(p.Items) != n {
			t.Fatalf("expected %d entries, got %s, %v", n, p.Items, err)
		}
		items := make([]item, n)
		for i, raw := range p.Items {
			if err := json.Unmarshal(raw, &items[i]); err != nil {
				t.Fatal(err)
			}
		}
		return items
	}
	report("Reel")
	for i, delay := range []int{40, 60, 595} {
		gap(delay)
		live, err := repo.ProgramState(ctx, signals.Program{NodeID: node, Generation: 1}, "", -1, 0)
		if err != nil || live.State != nil {
			t.Fatal("stale app was reported live", live, err)
		}
		if got := read(1)[0]; got.Outcome != "unknown" || got.EndedAt != nil || got.GapCount != i {
			t.Fatalf("gap was hidden, closed early or counted twice: %+v", got)
		}
		report("Reel")
	}
	grant, err := apps.Authenticate(ctx, token.Token)
	if err != nil {
		t.Fatal(err)
	}
	token, err = apps.Renew(ctx, grant)
	if err != nil {
		t.Fatal(err)
	}
	report("Reel")
	if got := read(1)[0]; got.Outcome != "playing" || got.GapCount != 3 || got.GapSeconds < 695 || got.EndedAt != nil {
		t.Fatal("did not resume or account for all unobserved time", got)
	}
	gap(45)
	token = launch()
	report("Reel")
	if got := read(2)[1]; got.StopReason != "app_restarted" || got.EndedAt == nil || !got.EndedAt.Equal(got.LastSeen) {
		t.Fatal("a new renderer bridged a reboot", got)
	}
	gap(55)
	report("New programme")
	if got := read(3)[1]; got.Outcome != "unknown" || got.EndedAt == nil || !got.EndedAt.Equal(got.LastSeen) {
		t.Fatal("different picture claimed continuity", got)
	}
	gap(601)
	if got := read(3)[0]; got.StopReason != "observation_gap" || got.EndedAt == nil || !got.EndedAt.Equal(got.LastSeen) {
		t.Fatal("long outage kept the interval alive", got)
	}
	report("New programme")
	if got := read(4)[0]; got.GapCount != 0 || got.Outcome != "playing" {
		t.Fatal("stale interval revived", got)
	}
}

func TestProgramLibraryLinksAndFailedSwitch(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	put("history-visibility-0001", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	apps := &appaccess.Service{Repository: repo}
	token, err := apps.Mint(ctx, node, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	const film = "95c202e7-0046-46eb-a13e-ab9c23aaa5bd"
	var seq int64
	send := func(state, title, id string) {
		t.Helper()
		seq++
		raw := fmt.Sprintf(`{"state":%q,"program":%q,"mediaId":%q}`, state, title, id)
		if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1, Seq: seq, State: json.RawMessage(raw)}, signalBearer(apps, token.Token)); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	send("playing", "Unknown", film)
	send("playing", "Invalid", "https://bad.example/?token=secret")
	send("playing", "Host", app.ID)
	exec(`INSERT INTO assets(id,name) VALUES($1,'video')`, film)
	exec(`INSERT INTO artifacts(digest,size_bytes,media_type,state) VALUES(repeat('a',64),10,'video/mp4','quarantined')`)
	exec(`INSERT INTO asset_artifacts VALUES($1,repeat('a',64),'original')`, film)
	exec(`INSERT INTO media(id,asset_id,title,created_by,updated_by) VALUES($1,$1,'Movie',$2,$2)`, film, app.CreatedBy)
	send("playing", "Quarantined", film)
	exec(`UPDATE artifacts SET state='missing'`)
	send("playing", "Missing", film)
	exec(`UPDATE artifacts SET state='ready',media_type='application/octet-stream'`)
	send("playing", "Unplayable", film)
	exec(`UPDATE artifacts SET media_type='image/png'`)
	exec(`UPDATE media SET thumbnail_source='node',thumbnail_digest=repeat('a',64),thumbnail_media_type='image/png',thumbnail_captured_at=now() WHERE id=$1`, app.ID)
	send("playing", "Private capture", film)
	exec(`UPDATE media SET thumbnail_source=NULL,thumbnail_digest=NULL,thumbnail_media_type=NULL,thumbnail_captured_at=NULL WHERE id=$1`, app.ID)
	exec(`UPDATE artifacts SET media_type='video/mp4'`)
	send("playing", "Movie", film)
	send("error", "Next film", film)
	var ok bool
	if err := db.QueryRow(`SELECT count(*)=8 AND count(media_id)=1 AND count(*) FILTER (WHERE title='Movie' AND media_id=$1 AND outcome='played' AND stop_reason='program_changed')=1 FROM playback_intervals`, film).Scan(&ok); err != nil || !ok {
		t.Fatal("a bad link, phantom start or failure attributed to the wrong programme", err)
	}
	p, err := repo.PlaybackHistory(ctx, page.PageRequest{Filters: map[string]string{"mediaId": film}})
	if err != nil || len(p.Items) != 1 {
		t.Fatal("unresolved IDs polluted where-played history", p, err)
	}
}
