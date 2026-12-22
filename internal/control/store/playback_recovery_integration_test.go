package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

// Model the choices separately from the assignment and timer mechanisms. Draw
// delayed phone actions from the complete history, not just the last screen.
func TestPlaybackGenerationFences(t *testing.T) {
	ctx := t.Context()
	repo, db, node, guide, put := remoteGuide(t)
	put("property-base-0001", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"remoteInput":true}`)
	actor := guide.CreatedBy
	var items []string
	for _, name := range []string{"poster", "film"} {
		id, err := repo.newUUID()
		if err != nil {
			t.Fatal(err)
		}
		item, _, err := repo.CreateWebMedia(ctx, media.Mutation{ActorID: actor}, media.Media{ID: id, Title: name, URL: "https://example.org/" + name})
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, item.ID)
	}
	rng := rand.New(rand.NewPCG(27, 923))
	generation := int64(1)
	base, override := guide.ID, ""
	timed, adopted := false, false
	var stale []remote.ControlSnapshot
	var lost *client.NodeReport
	var reportSeq int64
	var keypad int64
	revision := generation
	remoteService := remote.Service{Policies: repo, PublicURL: "https://control.example"}
	phone, err := remoteService.Create(ctx, node, generation)
	if err != nil {
		t.Fatal(err)
	}
	read := func() remote.ControlSnapshot {
		t.Helper()
		v, err := remoteService.ReadControls(ctx, phone.ID, phone.Token, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	write := func(id string, policy *ReturnPolicy) {
		t.Helper()
		// Advance the burst window independently of assignment deadlines.
		if _, err := db.Exec(`UPDATE playback_requests SET requested_at=now()-interval '1 minute' WHERE temporary AND requested_at>now()-interval '10 seconds'`); err != nil {
			t.Fatal(err)
		}
		key, err := repo.newUUID()
		if err != nil {
			t.Fatal(err)
		}
		svc := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
		_, err = svc.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: policy}), assignment.Mutation{ActorID: actor, IdempotencyKey: key}, node, assignment.Target{MediaID: id, ExpectedGeneration: &generation})
		if err != nil {
			t.Fatal(err)
		}
		generation++
		revision++
		adopted = false
		timed = policy != nil && policy.ForSeconds != nil
		if policy == nil {
			base, override = id, ""
		} else {
			override = id
		}
	}
	returned := func() { generation++; revision++; override = ""; timed = false; adopted = false }
	for step := range 240 {
		before := read()
		choice := rng.IntN(18)
		seconds := int64(7200)
		switch choice {
		case 0, 1, 2:
			policy := ReturnPolicy{}
			if choice != 0 {
				policy.ForSeconds = &seconds
			}
			write(items[rng.IntN(len(items))], &policy)
		case 3: // permanent reassignment
			write(items[rng.IntN(len(items))], nil)
		case 4: // explicit tune to the pinned app, launching if necessary
			_, changed, err := repo.ClearOverride(ctx, node, generation, actor, "tuned", guide.ID)
			if err != nil || changed != (override != "" && base == guide.ID) {
				t.Fatalf("step %d tune: changed=%v err=%v", step, changed, err)
			}
			if changed {
				returned()
			} else if base != guide.ID {
				write(guide.ID, nil)
			} else {
				if err := repo.AdvanceChoice(ctx, node, generation, revision); err != nil {
					t.Fatal(step, err)
				}
				revision++
			}
		case 5: // operator clear
			_, changed, err := repo.ClearOverride(ctx, node, generation, actor, "cleared", "")
			if err != nil || changed != (override != "") {
				t.Fatal(step, changed, err)
			}
			if changed {
				returned()
			}
		case 6, 7, 8: // scheduler, restart and player reconnect
			due := timed && rng.IntN(3) != 0
			if due {
				if _, err := db.Exec(`UPDATE node_overrides SET deadline=now()-interval '2 seconds' WHERE node_id=$1`, node); err != nil {
					t.Fatal(err)
				}
			}
			if choice == 7 {
				repo, err = New(db)
				if err != nil {
					t.Fatal(err)
				}
				remoteService.Policies = repo
			}
			if choice == 8 {
				_, _, err = repo.CurrentAssignment(ctx, node)
			} else {
				err = repo.expireOverrides(ctx, "")
			}
			if err != nil {
				t.Fatal(step, err)
			}
			if due {
				returned()
			}
		case 9: // phone Back to TV
			if before.Override {
				if err := remoteService.Post(ctx, phone.ID, phone.Token, remote.Event{Sequence: int64(step + 1), Type: "clear_override", Revision: before.Revision, ChoiceRevision: before.ChoiceRevision}); err != nil {
					t.Fatal(step, err)
				}
				returned()
			}
		case 10: // retry or adopt a stranded direct assignment without changing display
			err := repo.AdoptOverride(ctx, node, guide.ID, generation, revision)
			if adopted || override == "" && base != guide.ID {
				if err != nil {
					t.Fatal(step, err)
				}
				if !adopted {
					base, override = guide.ID, base
					adopted = true
				}
			} else if !errors.Is(err, assignment.ErrGenerationConflict) {
				t.Fatal("incorrect adoption", step, err)
			}
		case 11: // delayed generation-fenced request from an earlier upload
			if generation > 1 {
				old := int64(1) + rng.Int64N(generation-1)
				key, err := repo.newUUID()
				if err != nil {
					t.Fatal(err)
				}
				svc := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
				if _, err := svc.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: &ReturnPolicy{}}), assignment.Mutation{ActorID: actor, IdempotencyKey: key}, node, assignment.Target{MediaID: items[0], ExpectedGeneration: &old}); !errors.Is(err, assignment.ErrGenerationConflict) {
					t.Fatal("stale play", step, err)
				}
			}
		case 12: // first digit: its timer can fire many choices later
			keypad = revision
		case 13: // keypad completion, including guide-loading windows
			if keypad == 0 || base != guide.ID {
				break
			}
			err := remoteService.Post(ctx, phone.ID, phone.Token, remote.Event{Type: "key", Key: "ChannelNumber:66", Sequence: int64(step + 1), ChoiceRevision: keypad})
			if keypad != revision {
				if !errors.Is(err, remote.ErrStale) {
					t.Fatal(step, "stale keypad tune", err)
				}
			} else if err != nil {
				t.Fatal(step, err)
			} else if override != "" {
				returned()
				cmd, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: generation}, nil)
				if err != nil || cmd == nil || cmd.ChoiceRevision != revision {
					t.Fatal(step, "lost startup tune", cmd, err)
				}
			} else {
				revision++
			}
			keypad = 0
		case 14, 15:
			if override == "" {
				break
			}
			current, _, err := repo.CurrentAssignment(ctx, node)
			if err != nil {
				t.Fatal(err)
			}
			digest := current.ReleaseDigest
			if choice == 14 { // The renderer ended. It didn't request a return.
				for _, state := range []string{"playing", "ended", "ended"} {
					reportSeq++
					if _, err := repo.RecordReport(ctx, node, client.NodeReport{EventEpoch: node, Sequence: reportSeq, DesiredGenerationSeen: generation, ObservedGeneration: generation, RenderingReleaseDigest: &digest, CurrentContent: &client.CurrentContent{State: state, ReleaseDigest: digest}}); err != nil {
						t.Fatal(step, err)
					}
				}
				var ended bool
				if err := db.QueryRow(`SELECT ended_at IS NOT NULL AND stop_reason='ended' FROM playback_intervals WHERE node_id=$1 AND generation=$2 ORDER BY id DESC LIMIT 1`, node, generation).Scan(&ended); err != nil || !ended {
					t.Fatal(step, "renewed finished video", err)
				}
			} else { // failed report dropped before reaching the controller
				lost = &client.NodeReport{EventEpoch: node, DesiredGenerationSeen: generation, CandidateReleaseDigest: &digest, Conditions: []client.Condition{{Type: "Rendering", Reason: "PlaybackFailed"}}}
			}
		case 16:
			if lost == nil {
				break
			}
			reportSeq++
			lost.Sequence = reportSeq
			if _, err := repo.RecordReport(ctx, node, *lost); err != nil {
				t.Fatal(err)
			}
			if lost.DesiredGenerationSeen == generation && override != "" {
				returned()
			}
			lost = nil
		case 17: // a stale in-app action can't invalidate the chosen channel
			if revision > 1 {
				if err := repo.AdvanceChoice(ctx, node, generation, revision-1); !errors.Is(err, signals.ErrStale) {
					t.Fatal(step, "stale local tune", err)
				}
			}
		}
		after := read()
		if after.ChoiceRevision != revision {
			t.Fatalf("step %d choice %d: revision %d != %d", step, choice, after.ChoiceRevision, revision)
		}
		if before.Override && before.Revision != after.Revision {
			stale = append(stale, before)
		}
		if len(stale) > 0 {
			previous := stale[rng.IntN(len(stale))]
			if err := remoteService.Post(ctx, phone.ID, phone.Token, remote.Event{Sequence: int64(step + 1), Type: "clear_override", Revision: previous.Revision, ChoiceRevision: previous.ChoiceRevision}); !errors.Is(err, remote.ErrStale) {
				t.Fatal("stale phone Back", step, err)
			}
		}
		if generation > 1 {
			old := int64(1) + rng.Int64N(generation-1)
			for _, reason := range []string{"expired", "cleared"} {
				if _, ok, err := repo.ClearOverride(ctx, node, old, "", reason, ""); err != nil || ok {
					t.Fatal("stale return", step, reason, err)
				}
			}
			if err := repo.AdoptOverride(ctx, node, guide.ID, old, revision); !errors.Is(err, assignment.ErrGenerationConflict) {
				t.Fatal("stale adoption", step, err)
			}
		}
		want := base
		if override != "" {
			want = override
		}
		actual, found, err := repo.CurrentAssignment(ctx, node)
		if err != nil || !found || actual.DesiredGeneration != generation || actual.MediaID != want || after.Override != (override != "") {
			t.Fatalf("step %d action %d: want generation %d %s over %s; got %+v: %v", step, choice, generation, override, base, actual, err)
		}
		data, err := repo.NowPlaying(ctx, node)
		var screen struct{ Base, Override struct{ MediaID string } }
		if err != nil || json.Unmarshal(data, &screen) != nil || screen.Base.MediaID != base || screen.Override.MediaID != override {
			t.Fatalf("step %d action %d: base=%s override=%s: %s %v", step, choice, base, override, data, err)
		}
	}
}

func TestAdoptionMatchesSignedAssignmentAndBase(t *testing.T) {
	repo, db, node, guide, put := remoteGuide(t)
	ctx := t.Context()
	put("first-guide-001234", `{"mediaId":"`+guide.ID+`","expectedGeneration":0}`)
	web := func(id string, app bool) string {
		t.Helper()
		item, _, err := repo.CreateWebMedia(ctx, media.Mutation{ActorID: guide.CreatedBy}, media.Media{ID: id, URL: "https://example.org/" + id, Title: "Display", AppAccess: app})
		if err != nil {
			t.Fatal(err)
		}
		return item.ID
	}
	other := web("00000000-0000-4000-8000-000000000315", true)
	put("second-guide-012345", `{"mediaId":"`+other+`","expectedGeneration":1}`)
	if _, err := db.Exec(`UPDATE media SET app_access=false WHERE id=$1`, other); err != nil {
		t.Fatal(err)
	}
	if err := repo.AdoptOverride(ctx, node, guide.ID, 2, 2); !errors.Is(err, assignment.ErrGenerationConflict) {
		t.Fatal("classified signed app as direct after opt-out", err)
	}
	if _, err := db.Exec(`UPDATE media SET app_access=true WHERE id=$1`, other); err != nil {
		t.Fatal(err)
	}
	poster := web("00000000-0000-4000-8000-000000000316", false)
	put("direct-page-0123456", `{"mediaId":"`+poster+`","expectedGeneration":2}`)
	for range 2 {
		if err := repo.AdoptOverride(ctx, node, guide.ID, 3, 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.AdoptOverride(ctx, node, other, 3, 3); !errors.Is(err, assignment.ErrGenerationConflict) {
		t.Fatal("different valid guide silently replaced the base", err)
	}
	if restored, changed, err := repo.ClearOverride(ctx, node, 3, guide.CreatedBy, "cleared", ""); err != nil || !changed || restored.MediaID != guide.ID {
		t.Fatal("original base lost", restored, err)
	}
}

func TestRestoredTimedAssignment(t *testing.T) {
	ctx := t.Context()
	repo, db, node, guide, put := remoteGuide(t)
	put("restore-guide-0001", `{"mediaId":"`+guide.ID+`","expectedGeneration":0}`)
	item, _, err := repo.CreateWebMedia(ctx, media.Mutation{ActorID: guide.CreatedBy}, media.Media{ID: "00000000-0000-4000-8000-000000000315", Title: "Feature", URL: "https://example.org/feature"})
	if err != nil {
		t.Fatal(err)
	}
	svc := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
	seconds := int64(7200)
	req := PlaybackRequest{Route: "service:chiba:play", ID: item.ID, Policy: &ReturnPolicy{ForSeconds: &seconds}}
	played, err := svc.AssignTarget(WithPlayback(ctx, req), assignment.Mutation{ActorID: guide.CreatedBy, IdempotencyKey: "restore-clip-0001"}, node, assignment.Target{MediaID: item.ID})
	if err != nil {
		t.Fatal(err)
	}
	report := client.NodeReport{EventEpoch: node, Sequence: 1, ObservedGeneration: 2, DesiredGenerationSeen: 2, RenderingReleaseDigest: &played.Assignment.ReleaseDigest, CurrentContent: &client.CurrentContent{ReleaseDigest: played.Assignment.ReleaseDigest, State: "playing"}}
	if _, err := repo.RecordReport(ctx, node, report); err != nil {
		t.Fatal(err)
	}
	var deadline time.Time
	if err := db.QueryRow(`SELECT deadline FROM node_overrides WHERE node_id=$1`, node).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	fresh, err := repo.newUUID()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO assignments(id,node_id,desired_generation,release_id,release_digest,delivery_mode,created_by,remote_input,show_qr,media_id) SELECT $1,node_id,42,release_id,release_digest,delivery_mode,created_by,remote_input,show_qr,media_id FROM assignments WHERE id=$2`, fresh, played.Assignment.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE nodes SET desired_generation=42 WHERE id=$1`, node); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`SELECT rebind_playback($1,$2)`, played.Assignment.ID, fresh); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := db.QueryRow(`SELECT deadline=$2 AND request_id=$3 AND requester='operator' AND route=$4 AND temporary FROM node_overrides JOIN playback_requests USING(assignment_id) WHERE assignment_id=$1`, fresh, deadline, item.ID, req.Route).Scan(&ok); err != nil || !ok {
		t.Fatal("lost restored timer or identity", err)
	}
	report.Sequence++
	report.ObservedGeneration = 42
	report.DesiredGenerationSeen = 42
	if _, err := repo.RecordReport(ctx, node, report); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*)=2 AND bool_and((generation=2 AND outcome='unknown' AND ended_at=last_seen) OR (generation=42 AND request_id=$1 AND actor_id=$2 AND outcome='playing')) FROM playback_intervals`, item.ID, guide.CreatedBy).Scan(&ok); err != nil || !ok {
		t.Fatal("restore rewrote history or lost attribution", err)
	}
	if _, err := db.Exec(`UPDATE node_overrides SET deadline=now()-interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := repo.ClearOverride(ctx, node, 2, "", "expired", ""); err != nil || ok {
		t.Fatal("pre-restore timer won", err)
	}
	current, found, err := repo.CurrentAssignment(ctx, node)
	if err != nil || !found || current.DesiredGeneration != 43 || current.MediaID != guide.ID {
		t.Fatal(current, err)
	}
}

func TestPreLedgerUploadAttribution(t *testing.T) {
	repo, db, _, guide, _ := remoteGuide(t)
	ctx := t.Context()
	uploader := "00000000-0000-4000-8000-000000000354"
	if err := repo.EnsureActor(ctx, uploader, "Kai"); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	digest := strings.Repeat("b", 64)
	exec(`INSERT INTO artifacts(digest,size_bytes,media_type,state) VALUES($1,20,'image/png','ready')`, digest)
	for i := range 2 {
		id := func(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", 4000+i*10+n) }
		exec(`INSERT INTO assets(id,name) VALUES($1,'renamed.png')`, id(0))
		exec(`INSERT INTO asset_artifacts(asset_id,artifact_digest,role) VALUES($1,$2,'original')`, id(0), digest)
		if i == 0 {
			exec(`INSERT INTO uploads(id,completed_asset_id,name,declared_length,received_length,media_type,state,artifact_digest,created_by) VALUES($1,$2,'original.png',20,20,'image/png','complete',$3,$4)`, id(1), id(0), digest, uploader)
		}
		_, err := repo.CreateMedia(ctx, media.Mutation{ActorID: guide.CreatedBy, IdempotencyKey: id(2)}, media.Media{ID: id(2), AssetID: id(0), Title: "Poster", Playback: media.Playback{Fit: "fit"}})
		if err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := db.QueryRow(`SELECT requester_id=$1 AND CASE WHEN asset_id=$2 THEN uploader_id=$3 AND uploader='Kai' AND upload_id=$4 AND filename='original.png' ELSE uploader_id IS NULL AND uploader IS NULL AND upload_id IS NULL END FROM media_imports WHERE media_id=$5`, guide.CreatedBy, "00000000-0000-4000-8000-000000004000", uploader, id(1), id(2)).Scan(&ok); err != nil || !ok {
			t.Fatal(i, err)
		}
	}
}
