package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

func TestTemporaryGuidePromotion(t *testing.T) {
	ctx := t.Context()
	repo, db, node, guide, put := remoteGuide(t)
	poster, _, err := repo.CreateWebMedia(ctx, media.Mutation{ActorID: guide.CreatedBy}, media.Media{ID: "00000000-0000-4000-8000-000000000314", Title: "Poster", URL: "https://example.org/direct"})
	if err != nil {
		t.Fatal(err)
	}
	put("permanent-poster-0001", `{"mediaId":"`+poster.ID+`","expectedGeneration":0,"remoteInput":true}`)
	seconds := int64(60)
	svc := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
	_, err = svc.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: &ReturnPolicy{ForSeconds: &seconds}}), assignment.Mutation{ActorID: guide.CreatedBy, IdempotencyKey: "temporary-guide-0001"}, node, assignment.Target{MediaID: guide.ID})
	if err != nil {
		t.Fatal(err)
	}
	apps := appaccess.Service{Repository: repo}
	token, err := apps.Mint(ctx, node, guide.ID)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := apps.Authenticate(ctx, token.Token)
	if err != nil {
		t.Fatal(err)
	}
	authorized := func(ctx context.Context) bool { _, err := apps.Authenticate(ctx, token.Token); return err == nil }
	// Revocation during a request must roll back the promotion and its revision.
	if _, err := db.Exec(`UPDATE media SET app_access=false WHERE id=$1`, guide.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppChoice(ctx, grant, 2, authorized); !errors.Is(err, signals.ErrStale) && !errors.Is(err, appaccess.ErrUnauthorized) {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE media SET app_access=true WHERE id=$1`, guide.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppChoice(ctx, grant, 2, func(context.Context) bool { return false }); !errors.Is(err, appaccess.ErrUnauthorized) {
		t.Fatal(err)
	}
	var armed bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT FROM node_overrides WHERE node_id=$1 AND deadline IS NOT NULL)`, node).Scan(&armed); err != nil || !armed {
		t.Fatal("untrusted promotion", err)
	}
	if err := repo.AppChoice(ctx, grant, 2, authorized); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE node_overrides SET deadline=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"expired", "failed", "cleared"} {
		if _, ok, err := repo.ClearOverride(ctx, node, 2, "", reason, ""); err != nil || ok {
			t.Fatal("old return won", reason, err)
		}
	}
	if current, err := apps.Authenticate(ctx, token.Token); err != nil || current.Generation != 2 || current.MediaID != guide.ID || current.ChoiceRevision != 3 {
		t.Fatal("promotion reloaded guide", current, err)
	}
}

func TestLegacyGuideRelaunch(t *testing.T) {
	ctx := t.Context()
	repo, _, node, guide, put := remoteGuide(t)
	put("legacy-guide-launch-01", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"remoteInput":true}`)
	apps := appaccess.Service{Repository: repo}
	old, err := apps.Mint(ctx, node, guide.ID)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := apps.Authenticate(ctx, old.Token)
	if err != nil {
		t.Fatal(err)
	}
	heartbeat := func() {
		t.Helper()
		_, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 1, Seq: 10, State: json.RawMessage(`{"state":"guide"}`)}, func(c context.Context) bool {
			_, err := apps.Authenticate(c, old.Token)
			return err == nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	heartbeat()
	if _, err := apps.Renew(ctx, grant); err != nil {
		t.Fatal(err)
	}
	sessions := remote.Service{Policies: repo, PublicURL: "https://control.example"}
	phone, err := sessions.Create(ctx, node, 1)
	if err != nil {
		t.Fatal(err)
	}
	press := func(key string, revision int64) {
		t.Helper()
		if err := sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Sequence: revision, Type: "key", Key: key, ChoiceRevision: revision}); err != nil {
			t.Fatal(err)
		}
	}
	press("ChannelUp", 1)
	if page, err := sessions.PollApp(ctx, node, phone.ID, 1, 0, time.Millisecond); err != nil || len(page.Events) != 1 || page.Events[0].Key != "ChannelUp" {
		t.Fatal("renewal broke legacy delivery", page, err)
	}
	if _, err := apps.Mint(ctx, node, guide.ID); err != nil {
		t.Fatal(err)
	}
	heartbeat()
	press("ChannelNumber:67", 2)
	cmd, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 1, Seq: 11, State: json.RawMessage(`{"state":"guide","lineupReady":true}`)}, func(context.Context) bool { return true })
	if err != nil || cmd == nil || cmd.Type != "remote.tune.v1" || cmd.ChoiceRevision != 3 || !strings.Contains(string(cmd.Payload), "ChannelNumber:67") {
		t.Fatal("first post-relaunch tune lost before upgraded guide reported", cmd, err)
	}
}

func TestNewGuideStartupMailbox(t *testing.T) {
	ctx := t.Context()
	repo, db, node, guide, put := remoteGuide(t)
	assigned := put("new-launch-guide-00001", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"remoteInput":true}`)
	if _, err := db.Exec(`INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at) VALUES($1,$1,$2,gen_random_uuid(),'cable.tune.v1','{"key":"Guide"}',now()+interval '1 minute')`, node, assigned.ID); err != nil {
		t.Fatal(err)
	}
	sessions := remote.Service{Policies: repo, PublicURL: "https://control.example"}
	phone, err := sessions.Create(ctx, node, 1)
	if err != nil {
		t.Fatal(err)
	}
	press := func(key string, r int64) error {
		return sessions.Post(ctx, phone.ID, phone.Token, remote.Event{Sequence: 1, Type: "key", Key: key, ChoiceRevision: r})
	}
	if err := press("ChannelNumber:67", 1); err != nil {
		t.Fatal(err)
	}
	if page, err := sessions.PollApp(ctx, node, phone.ID, 1, 0, 0); err != nil || len(page.Events) != 0 {
		t.Fatal("tune entered discarded cursor page", page, err)
	}
	cmd, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 1}, nil)
	if err != nil || cmd == nil || cmd.ChoiceRevision != 2 || !strings.Contains(string(cmd.Payload), "ChannelNumber:67") {
		t.Fatal("pending signed tune was not durably replaced", cmd, err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: 1, Seq: 1, State: json.RawMessage(`{"lineupReady":true}`), Ack: &client.SignalAck{ID: cmd.ID, Result: "accepted"}}, func(context.Context) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.PollApp(ctx, node, phone.ID, 1, 0, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"Enter", "Escape", "Backspace"} {
		for _, r := range []int64{0, 1} {
			if err := press(key, r); !errors.Is(err, remote.ErrStale) {
				t.Fatal("unfenced navigation", key, r, err)
			}
		}
	}
	for _, event := range []struct {
		key string
		r   int64
	}{{"VolumeUp", 1}, {"ChannelUp", 2}, {"ChannelUp", 3}} {
		if err := press(event.key, event.r); err != nil {
			t.Fatal(err)
		}
	}
	page, err := sessions.PollApp(ctx, node, phone.ID, 1, 0, time.Millisecond)
	if err != nil || page.ChoiceRevision != 4 || len(page.Events) != 3 || page.Events[0].Key != "VolumeUp" || page.Events[1].ChoiceRevision != 3 || page.Events[2].ChoiceRevision != 4 {
		t.Fatal("ordered poll batch", page, err)
	}
}
