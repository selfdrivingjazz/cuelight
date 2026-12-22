package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/control/transaction"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

// Exercise both orders of each pair at the shared commit boundary. Inputs
// that share an endpoint intentionally share a handler here: the UI and
// signed-request tests cover capture, grant checks and serialization. Each
// attempt runs against a real assignment, mailbox, app token and phone session.
// Savepoints keep delayed attempts independent even when assignment publication
// made provisional inserts before discovering a conflict.
func TestChoiceInputMatrix(t *testing.T) {
	repo, db, node, guide, put := remoteGuide(t)
	put("matrix-guide-0001", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"remoteInput":true}`)
	poster, _, err := repo.CreateWebMedia(t.Context(), media.Mutation{ActorID: guide.CreatedBy}, media.Media{ID: "00000000-0000-4000-8000-000000000314", Title: "Poster", URL: "https://example.org/feature"})
	if err != nil {
		t.Fatal(err)
	}
	ordinary, _, err := repo.CreateWebMedia(t.Context(), media.Mutation{ActorID: guide.CreatedBy}, media.Media{
		ID: "00000000-0000-4000-8000-000000000315", Title: guide.Title, URL: "https://apps.example/game/?deployment=campus", AppAccess: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	type input struct{ name, kind string }
	inputs := []input{
		{"ChannelUp", "channel"}, {"ChannelDown", "channel"}, {"Guide", "channel"}, {"ChannelNumber:66", "channel"}, {"phone-back", "phone-back"},
		{"Enter", "navigation"}, {"Escape", "navigation"}, {"Backspace", "navigation"}, {"VolumeUp", "volume"},
		{"PageUp", "local"}, {"PageDown", "local"}, {"local-guide", "local"}, {"local-number", "local"}, {"local-click", "local"},
		{"signed-tune", "signed"}, {"kiosk-tune", "signed"}, {"mcp-play", "play"}, {"generated-upload", "play"}, {"url-import", "play"}, {"dashboard-play", "play"}, {"permanent-url", "permanent"},
		{"operator-assignment", "permanent"},
		{"mcp-clear", "clear"}, {"kiosk-back", "clear"}, {"dashboard-back", "clear"}, {"expiry", "expiry"}, {"failure", "failure"}, {"adopt", "adopt"}, {"restore", "restore"},
	}
	for _, phase := range []string{"ready", "launching", "interrupted", "temporary-guide", "stranded", "legacy-guide", "ordinary-app", "app-over-cable", "empty", "off-air", "watching"} {
		t.Run(phase, func(t *testing.T) {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			ctx, _ := transaction.Bind(t.Context(), tx)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, q, args...); err != nil {
					t.Fatal(err)
				}
			}
			type screen struct {
				generation, revision                  int64
				assignment, media, base, mail, digest string
			}
			read := func() screen {
				t.Helper()
				var s screen
				err := tx.QueryRowContext(ctx, `SELECT n.desired_generation,n.choice_revision,a.id::text,a.media_id::text,coalesce(o.base_id::text,''),coalesce(cmd.id::text,''),a.release_digest
 FROM nodes n JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation
 LEFT JOIN node_overrides o ON o.assignment_id=a.id LEFT JOIN node_signals cmd ON cmd.assignment_id=a.id AND cmd.result IS NULL
 WHERE n.id=$1`, node).Scan(&s.generation, &s.revision, &s.assignment, &s.media, &s.base, &s.mail, &s.digest)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			svc := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
			assign := func(s screen, id, route string, temporary bool) error {
				key, err := repo.newUUID()
				if err != nil {
					t.Fatal(err)
				}
				req := PlaybackRequest{Route: route, ExpectedChoiceRevision: &s.revision}
				if temporary {
					seconds := int64(600)
					req.Policy = &ReturnPolicy{ForSeconds: &seconds}
				}
				target := assignment.Target{MediaID: id, ExpectedGeneration: &s.generation}
				if route == "operator-assignment" {
					target.ExpectedChoiceRevision, req.ExpectedChoiceRevision = &s.revision, nil
				}
				_, err = svc.AssignTarget(WithPlayback(ctx, req), assignment.Mutation{ActorID: guide.CreatedBy, IdempotencyKey: key}, node, target)
				return err
			}
			// Retain the actual previous grant when testing a gesture
			// arriving after the old guide has left the screen.
			apps := appaccess.Service{Repository: repo}
			var grant appaccess.Grant
			var token appaccess.Token
			openGuide := func() {
				token, err = apps.Mint(ctx, node, guide.ID)
				if err != nil {
					t.Fatal(err)
				}
				grant, err = apps.Authenticate(ctx, token.Token)
				if err != nil {
					t.Fatal(err)
				}
			}
			openGuide()
			if phase == "interrupted" || phase == "stranded" || phase == "temporary-guide" {
				if err := assign(read(), poster.ID, "setup", phase == "interrupted"); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "temporary-guide" {
				if err := assign(read(), guide.ID, "setup", true); err != nil {
					t.Fatal(err)
				}
				openGuide()
			}
			if phase == "ordinary-app" || phase == "app-over-cable" {
				if err := assign(read(), ordinary.ID, "setup", phase == "app-over-cable"); err != nil {
					t.Fatal(err)
				}
			}
			start := read()
			var state string
			switch phase {
			case "ready", "empty", "off-air":
				state = `{"state":"guide","lineupReady":true}`
			case "watching":
				state = `{"state":"playing","channel":{"id":"00000000-0000-4000-8000-000000000067","name":"Weather","number":67},"lineupReady":true}`
			case "legacy-guide":
				state = `{"state":"guide"}`
			case "ordinary-app", "app-over-cable":
				// A signed game's own report is not a Cable capability.
				state = `{"state":"playing","level":3}`
			}
			if state != "" {
				exec(`INSERT INTO node_program_state(node_id,assignment_id,event_epoch,seq,state,seen_at) VALUES($1,$2,$1,1,$3,now())`, node, start.assignment, state)
			}
			// Local input is resolved by the document before claiming. Enter
			// selects from a populated grid; Back exits the player. A legacy
			// document never claims a revision for a local gesture.
			claims := func(in input) bool {
				if in.kind == "navigation" {
					if in.name == "Enter" {
						return phase == "ready"
					}
					return phase == "watching"
				}
				if start.media != guide.ID || phase == "launching" || phase == "legacy-guide" {
					return false
				}
				if phase == "empty" || phase == "off-air" {
					return in.name == "local-guide"
				}
				return true
			}
			signedCommand := func() {
				exec(`INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at)
 SELECT id,event_epoch,$2,gen_random_uuid(),'cable.tune.v1','{"key":"ChannelNumber:67","channelId":"00000000-0000-4000-8000-000000000067"}',clock_timestamp()+interval '45 seconds' FROM nodes WHERE id=$1
 ON CONFLICT(node_id) DO UPDATE SET id=excluded.id,assignment_id=excluded.assignment_id,type=excluded.type,payload=excluded.payload`, node, read().assignment)
			}
			if phase == "launching" {
				signedCommand()
				start = read()
			}
			// Restore is an offline barrier, not a replayable client request.
			// Republish *the winner* over a live choice floor in both orders.
			republish := func(s screen) {
				fresh, err := repo.newUUID()
				if err != nil {
					t.Fatal(err)
				}
				exec(`INSERT INTO assignments(id,node_id,desired_generation,release_id,release_digest,delivery_mode,created_by,remote_input,show_qr,media_id) SELECT $1,node_id,desired_generation+1,release_id,release_digest,delivery_mode,created_by,remote_input,show_qr,media_id FROM assignments WHERE id=$2`, fresh, s.assignment)
				exec(`UPDATE nodes SET choice_revision=choice_revision+10 WHERE id=$1`, node)
				exec(`UPDATE nodes SET desired_generation=desired_generation+1 WHERE id=$1`, node)
				exec(`SELECT rebind_playback($1,$2)`, s.assignment, fresh)
				if got := read(); got.generation != s.generation+1 || got.revision != s.revision+11 || got.base != s.base || got.media != s.media || got.mail != "" {
					t.Fatal("restore lost winner", s, got)
				}
			}
			for _, winner := range inputs {
				exec("SAVEPOINT origin")
				sessions := remote.Service{Policies: repo, PublicURL: "https://control.example"}
				phone, err := sessions.Create(ctx, node, start.generation)
				if err != nil {
					t.Fatal(err)
				}
				controls, err := sessions.ReadControls(ctx, phone.ID, phone.Token, "", 0)
				if err != nil {
					t.Fatal(err)
				}
				if state != "" {
					if _, err := sessions.PollApp(ctx, node, phone.ID, start.generation, 0, time.Millisecond); err != nil {
						t.Fatal(err)
					}
				}
				apply := func(in input) error {
					s := start
					req := WithPlayback(ctx, PlaybackRequest{Route: in.name, ExpectedChoiceRevision: &s.revision})
					switch in.kind {
					case "channel", "navigation", "volume", "phone-back":
						e := remote.Event{Type: "key", Key: in.name, ChoiceRevision: s.revision, Sequence: 1}
						if in.kind == "phone-back" {
							e.Type = "clear_override"
							e.Key = ""
							e.Revision = controls.Revision
							if !controls.Override {
								// A well-formed Back press from another interruption.
								e.Revision = "active_interruption_99"
							}
						}
						if err := sessions.Post(ctx, phone.ID, phone.Token, e); err != nil || in.kind != "navigation" {
							return err
						}
						fallthrough
					case "local":
						if !claims(in) {
							return nil
						}
						return repo.AppChoice(ctx, grant, s.revision, func(c context.Context) bool { _, err := apps.Authenticate(c, token.Token); return err == nil })
					case "signed":
						_, restored, err := repo.ClearOverride(req, node, s.generation, guide.CreatedBy, "tuned", guide.ID)
						if err != nil {
							return err
						}
						if !restored {
							if s.media != guide.ID || s.base != "" {
								err = assign(s, guide.ID, in.name, false)
							} else {
								err = repo.AdvanceChoice(ctx, node, s.generation, s.revision)
							}
							if err != nil {
								return err
							}
						}
						signedCommand()
						return nil
					case "play", "permanent":
						return assign(s, poster.ID, in.name, in.kind == "play")
					case "clear", "expiry":
						reason := "cleared"
						if in.kind == "expiry" {
							reason = "expired"
							req = ctx
							exec(`UPDATE node_overrides SET deadline=clock_timestamp()-interval '1 second' WHERE assignment_id=$1`, s.assignment)
						}
						_, _, err := repo.ClearOverride(req, node, s.generation, guide.CreatedBy, reason, "")
						return err
					case "failure":
						_, err := repo.RecordReport(ctx, node, client.NodeReport{EventEpoch: node, Sequence: 1, DesiredGenerationSeen: s.generation, CandidateReleaseDigest: &s.digest, Conditions: []client.Condition{{Type: "Rendering", Reason: "PlaybackFailed"}}})
						return err
					case "adopt":
						return repo.AdoptOverride(ctx, node, guide.ID, s.generation, s.revision)
					case "restore":
						republish(read())
						return nil
					}
					panic(in.name)
				}
				// Which inputs can change playback on this screen is independent
				// of the service result. Metadata and unrelated keys never fence.
				changes := func(in input) bool {
					switch in.kind {
					case "phone-back", "clear", "expiry", "failure":
						return start.base != ""
					case "local", "navigation":
						return claims(in)
					case "volume", "adopt":
						return false
					default:
						return true
					}
				}
				allowedRejection := func(err error) bool {
					return errors.Is(err, remote.ErrStale) || errors.Is(err, signals.ErrStale) || errors.Is(err, assignment.ErrGenerationConflict) || errors.Is(err, ErrStaleObservation) || errors.Is(err, appaccess.ErrUnauthorized)
				}
				err = apply(winner)
				if err != nil && (!allowedRejection(err) || changes(winner) || winner.kind == "volume" || winner.kind == "navigation" || winner.kind == "adopt" && phase == "stranded") {
					t.Fatal(winner.name, err)
				}
				after := read()
				if (after.revision > start.revision) != changes(winner) {
					t.Fatal("wrong fence", winner.name, start, after)
				}
				if changes(winner) && winner.kind != "restore" && winner.kind != "play" && after.base != "" {
					t.Fatal("timer survived", winner.name)
				}
				if winner.kind == "volume" {
					page, err := sessions.Poll(ctx, node, phone.ID, 0, 0)
					if err != nil || len(page.Events) != 1 || page.Events[0].Key != winner.name || after != start {
						t.Fatal("volume must reach the player without changing playback", page, err, start, after)
					}
				}
				if winner.kind == "channel" {
					switch phase {
					case "interrupted", "app-over-cable", "launching", "temporary-guide":
						if after.media != guide.ID || after.mail == "" || after.mail == start.mail {
							t.Fatal("phone did not target Cable", winner.name, after)
						}
						cmd, err := repo.ExchangeSignals(ctx, node, guide.ID, signals.Exchange{Generation: after.generation}, nil)
						var payload struct{ Key string }
						if err != nil || cmd == nil || cmd.Type != "remote.tune.v1" || cmd.ChoiceRevision != after.revision || json.Unmarshal(cmd.Payload, &payload) != nil || payload.Key != winner.name {
							t.Fatal("missing restored channel command", winner.name, cmd, err)
						}
					default:
						page, err := sessions.Poll(ctx, node, phone.ID, 0, 0)
						if err != nil || after.mail != "" || len(page.Events) != 1 || page.Events[0].Key != winner.name {
							t.Fatal("expected ordinary phone event", winner.name, page, err)
						}
					}
				}
				if winner.kind == "adopt" && phase == "stranded" && after.base == "" {
					t.Fatal("missing adopted base")
				}
				for _, late := range inputs {
					exec("SAVEPOINT late")
					err := apply(late)
					if err != nil && (late.kind == "volume" || !allowedRejection(err)) {
						t.Fatal(winner.name, "then", late.name, err)
					}
					got := read()
					if late.kind != "restore" {
						if changes(winner) && got != after {
							t.Fatal("delayed input displaced winner", winner.name, late.name, after, got)
						}
						if !changes(winner) && changes(late) && got.revision <= after.revision {
							t.Fatal("non-choice fenced valid input", winner.name, late.name, err)
						}
					}
					exec("ROLLBACK TO late; RELEASE late")
				}
				exec("ROLLBACK TO origin; RELEASE origin")
			}
		})
	}
}
