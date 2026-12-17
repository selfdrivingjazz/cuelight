package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/persistence"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

func signalBearer(apps *appaccess.Service, token string) func(context.Context) bool {
	return func(ctx context.Context) bool {
		_, err := apps.Authenticate(ctx, token)
		return err == nil
	}
}

func TestPostgresSignalCredentialChangesDuringUpload(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	assigned := put("app-signal-credential-check", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	const id = "c96d2311-3ee0-40bf-b059-1d207a26c337"
	if _, err := db.Exec(`INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at)
 VALUES($1,$1,$2,$3,'slides.next','{}',now()+interval '45 seconds')`, node, assigned.ID, id); err != nil {
		t.Fatal(err)
	}
	apps := &appaccess.Service{Repository: repo}
	handler := appaccess.NewAppHandler(appaccess.AppDependencies{Service: apps, Signals: repo})
	for _, change := range []string{"delete", "expire", "disable"} {
		t.Run(change, func(t *testing.T) {
			token, err := apps.Mint(ctx, node, app.ID)
			if err != nil {
				t.Fatal(err)
			}
			body := &signalUpload{Reader: strings.NewReader(`{"seq":7,"state":{"slide":5},"ack":{"id":"` + id + `","result":"accepted"},"waitSeconds":0}`), start: func() {
				query := map[string]string{
					"delete":  `DELETE FROM app_tokens`,
					"expire":  `UPDATE app_tokens SET created_at=now()-interval '1 day',expires_at=now()-interval '1 second'`,
					"disable": `UPDATE media SET app_access=false`,
				}[change]
				if _, err := db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}}
			req := httptest.NewRequest("POST", "/app/signals:exchange", body)
			req.Header.Set("Authorization", "Bearer "+token.Token)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			out, err := repo.ProgramState(ctx, signals.Program{NodeID: node, Generation: 1}, id, 0, 0)
			if w.Code != 401 || err != nil || out.Delivery != "pending" || out.State != nil {
				t.Fatal("revoked credential committed a report", w.Code, out, err)
			}
		})
	}
	// Disabling the app must not transfer its mailbox to the host.
	if _, err := repo.ExchangeSignals(ctx, node, "", signals.Exchange{Generation: 1}, nil); !errors.Is(err, signals.ErrStale) {
		t.Fatal("host consumed a disabled app's signal", err)
	}
}

type signalUpload struct {
	*strings.Reader
	start func()
}

func (r *signalUpload) Read(p []byte) (int, error) {
	if r.start != nil {
		r.start()
		r.start = nil
	}
	return r.Reader.Read(p)
}

func TestPostgresSignalRecovery(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	assigned := put("signal-recovery-123456789", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	apps := appaccess.Service{Repository: repo}
	issue := func() func(context.Context) bool {
		token, err := apps.Mint(ctx, node, app.ID)
		if err != nil {
			t.Fatal(err)
		}
		return signalBearer(&apps, token.Token)
	}
	old := issue()
	x := signals.Exchange{Generation: 1, Seq: 100, State: json.RawMessage(`{"slide":8}`)}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, x, old); err != nil {
		t.Fatal(err)
	}
	const id = "c96d2311-3ee0-40bf-b059-1d207a26c337"
	if _, err := db.Exec(`INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at)
 VALUES($1,$1,$2,$3,'slides.next','{}',now()+interval '45 seconds')`, node, assigned.ID, id); err != nil {
		t.Fatal(err)
	}
	// Native recovery changes credentials and event epoch but keeps generation.
	err := repo.inTransaction(ctx, func(ctx context.Context, _ *sql.Tx) error {
		n, err := repo.Node(ctx, node)
		if err != nil {
			return err
		}
		now := time.Now()
		if _, err = repo.RevokeNodeCredentials(ctx, node, now); err != nil {
			return err
		}
		n.EventEpoch, err = repo.newUUID()
		if err != nil {
			return err
		}
		if err = repo.UpdateNode(ctx, n); err != nil {
			return err
		}
		return repo.CreateCredential(ctx, pki.Credential{NodeID: node, Serial: "replacement", NotAfter: now.Add(time.Hour), CreatedAt: now})
	})
	if err != nil {
		t.Fatal(err)
	}
	program := signals.Program{NodeID: node, Generation: 1}
	if out, err := repo.ProgramState(ctx, program, id, 0, 0); err != nil || out.State != nil || out.Delivery != "superseded" {
		t.Fatal("old holder's mailbox remained visible", out, err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, x, old); !errors.Is(err, appaccess.ErrUnauthorized) {
		t.Fatal("old grant published after recovery", err)
	}
	next := issue()
	if cmd, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1}, next); err != nil || cmd != nil {
		t.Fatal("new holder received an old signal", cmd, err)
	}
	x.Seq, x.State = 1, json.RawMessage(`{"slide":1}`)
	x.Ack = &client.SignalAck{ID: id, Result: "accepted"}
	x.CausedBy = id
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, x, next); err != nil {
		t.Fatal(err)
	}
	if out, err := repo.ProgramState(ctx, program, id, 0, 0); err != nil || out.Seq != 1 || out.CausedBy != "" || out.Ack != nil {
		t.Fatal("recovery inherited a sequence or receipt", out, err)
	}
	var acked bool
	if err := db.QueryRow(`SELECT result IS NOT NULL FROM node_signals WHERE node_id=$1`, node).Scan(&acked); err != nil || acked {
		t.Fatal("new holder acknowledged a previous signal", acked, err)
	}
}

func TestPostgresSignalLifecycle(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	assignment := put("signal-launch-123456789", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	program := signals.Program{NodeID: node, Generation: 1, MediaID: app.ID}
	const id = "c96d2311-3ee0-40bf-b059-1d207a26c337"
	exec := func(query string, values ...any) {
		t.Helper()
		if _, err := db.Exec(query, values...); err != nil {
			t.Fatal(err)
		}
	}
	apps := appaccess.Service{Repository: repo}
	issued, err := apps.Mint(ctx, node, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	auth := signalBearer(&apps, issued.Token)
	exec(`INSERT INTO node_signals (node_id,event_epoch,assignment_id,id,type,payload,expires_at) VALUES ($1,$1,$2,$3,'slides.next','{"delta":1}',now()+interval '45 seconds')`, node, assignment.ID, id)
	if _, err := repo.ExchangeSignals(ctx, node, "", signals.Exchange{Generation: 1}, auth); !errors.Is(err, signals.ErrStale) {
		t.Fatal("renderer could consume an app signal", err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 2}, auth); !errors.Is(err, signals.ErrStale) {
		t.Fatal("future generation accepted", err)
	}
	read := func() signals.Snapshot {
		t.Helper()
		out, err := repo.ProgramState(ctx, program, id, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	exchange := func(x signals.Exchange) *client.Signal {
		t.Helper()
		x.Generation = 1
		cmd, err := repo.ExchangeSignals(ctx, node, app.ID, x, auth)
		if err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	for range 2 {
		if cmd := exchange(signals.Exchange{}); cmd == nil || cmd.ID != id || cmd.Generation != 1 {
			t.Fatalf("missing redelivery: %#v", cmd)
		}
		var err error
		repo, err = New(db)
		if err != nil {
			t.Fatal(err)
		}
	}
	x := signals.Exchange{State: json.RawMessage(`{"slide":4}`), Seq: 20, CausedBy: id, Ack: &client.SignalAck{ID: id, Result: "accepted", Status: json.RawMessage(`{"selected":4}`)}}
	if cmd := exchange(x); cmd != nil {
		t.Fatal("re-delivered acknowledged signal")
	}
	x.Ack.Result = "failed"
	x.Ack.Status = nil
	x.State = json.RawMessage(`{"slide":5}`)
	exchange(x)
	x.Seq = 19
	exchange(x)
	if out := read(); out.Delivery != "accepted" || out.Ack == nil || string(out.Ack.Status) != `{"selected":4}` || out.Seq != 20 || out.CausedBy != id || string(out.State) != `{"slide":4}` {
		t.Fatalf("first receipt or latest report lost: %#v", out)
	}
	x.Seq = 21
	x.CausedBy = ""
	exchange(x)
	if out := read(); out.CausedBy != "" || out.Seq != 21 {
		t.Fatal("local change inherited earlier signal", out)
	}
	exec(`UPDATE node_program_state SET seen_at=now()-interval '26 seconds'`)
	if out := read(); out.State != nil || out.Seq != 0 {
		t.Fatal("stale state", out)
	}
	exec(`UPDATE node_signals SET expires_at=now()-interval '1 second',result=NULL,status=NULL`)
	x.Seq = 22
	x.CausedBy = id
	if cmd := exchange(x); cmd != nil {
		t.Fatal("delivered expired signal")
	}
	if out := read(); out.Delivery != "expired" || out.Ack != nil || out.CausedBy != "" || out.Seq != 22 {
		t.Fatal("accepted expired receipt", out)
	}
	put("signal-refresh-123456789", `{"mediaId":"`+app.ID+`","expectedGeneration":1}`)
	if _, err := repo.ProgramState(ctx, program, id, 0, 0); !errors.Is(err, signals.ErrStale) {
		t.Fatal("old generation read", err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, x, auth); !errors.Is(err, signals.ErrStale) {
		t.Fatal("old generation write", err)
	}
	program.Generation = 2
	if out := read(); out.State != nil || out.Delivery != "superseded" {
		t.Fatal("same app inherited previous mailbox", out)
	}
}

func TestPostgresPlayerSignalProtocol(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	if _, err := db.Exec(`UPDATE media SET app_access=false WHERE id=$1`, app.ID); err != nil {
		t.Fatal(err)
	}
	assigned := put("non-app-activation-123456789", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	// Enabling access does not change the page already running.
	if _, err := db.Exec(`UPDATE media SET app_access=true WHERE id=$1`, app.ID); err != nil {
		t.Fatal(err)
	}
	apps := appaccess.Service{Repository: repo}
	if _, err := apps.Mint(ctx, node, app.ID); !errors.Is(err, appaccess.ErrForbidden) {
		t.Fatal("minted an app credential for a plain website", err)
	}
	if _, err := db.Exec(`INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at) VALUES($1,$1,$2,gen_random_uuid(),'slides.next','{}',now()+interval '45 seconds')`, node, assigned.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1}, nil); !errors.Is(err, signals.ErrStale) {
		t.Fatal("wrong consumer", err)
	}
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{}`, 400}, {`null`, 400}, {`{"generation":1,"future":1}`, 400}, {`{"generation":1,"waitSeconds":11}`, 400},
		{`{"generation":1,"state":[],"seq":1}`, 400}, {`{"generation":1,"seq":1,"state":{"a":"` + strings.Repeat("é", 4096) + `"}}`, 400},
		{`{"generation":1,"ack":{"id":"b3d54644-8794-4443-9ea6-f5f14d449ad3","result":"ignored","status":{"a":"` + strings.Repeat("é", 2048) + `"}}}`, 400},
		{`{"generation":1,"waitSeconds":0}` + strings.Repeat(" ", 16384), 400},
		{`{"generation":2,"waitSeconds":0}`, 409}, {`{"generation":1,"waitSeconds":0}`, 200},
	} {
		w := httptest.NewRecorder()
		appaccess.PlayerSignals(repo, func(*http.Request) (string, error) { return node, nil }).ServeHTTP(w, httptest.NewRequest("POST", "/player/signals:exchange", strings.NewReader(tc.body)))
		if w.Code != tc.code || strings.Contains(w.Body.String(), "slides.next") != (tc.code == 200) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	checks := 0
	h := appaccess.PlayerSignals(repo, func(*http.Request) (string, error) {
		checks++
		if checks == 1 {
			return node, nil
		}
		return "", appaccess.ErrUnauthorized
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/player/signals:exchange", strings.NewReader(`{"generation":1}`)))
	if w.Code != 401 || strings.Contains(w.Body.String(), "slides.next") {
		t.Fatal("disclosed signal after revocation", w.Code)
	}
	if _, err := db.Exec(`INSERT INTO node_capability_reports(node_id,report,updated_at) VALUES($1,'{}',now())
 ON CONFLICT(node_id) DO UPDATE SET report='{}'`, node); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE node_signals SET result='unsupported'`); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"": "unsupported", "e92d8a90-38fd-46b9-9106-2ab8c2aee551": "superseded"} {
		out, err := repo.ProgramState(ctx, signals.Program{NodeID: node, Generation: 1}, id, 0, 0)
		if err != nil || out.Delivery != want || out.Ack != nil {
			t.Fatal("invented a receipt for the wrong signal", out, err)
		}
	}
}

func TestPostgresSignalRollbackKeepsTokenAndGeneration(t *testing.T) {
	repo, db, node, app, put := remoteGuide(t)
	ctx := t.Context()
	put("signal-rollback-123456789", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	apps := appaccess.Service{Repository: repo}
	issued, err := apps.Mint(ctx, node, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1, Seq: 1, State: json.RawMessage(`{"slide":3}`)}, signalBearer(&apps, issued.Token)); err != nil {
		t.Fatal(err)
	}
	fs := os.DirFS("../../../migrations")
	ms, err := persistence.LoadMigrations(fs)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(ms) - 1; i >= 0 && ms[i].Name >= "0023_node_signals.sql"; i-- {
		if _, err := db.Exec(ms[i].Down); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM cuelight_schema_migrations WHERE name=$1`, ms[i].Name); err != nil {
			t.Fatal(err)
		}
	}
	// Check the pre-epoch token on the downgraded schema, then authenticate
	// it with the current service after the credential epoch is backfilled.
	hash := sha256.Sum256([]byte(issued.Token))
	var generation int64
	err = db.QueryRowContext(ctx, `SELECT a.desired_generation FROM app_tokens t
 JOIN nodes n ON n.id=t.node_id JOIN assignments a ON a.id=t.assignment_id
 WHERE t.token_hash=$1 AND t.expires_at>now() AND a.node_id=n.id AND a.media_id=t.media_id
 AND a.desired_generation=n.desired_generation AND `+nodeActiveClause("now()"), hash[:]).Scan(&generation)
	if err != nil || generation != 1 {
		t.Fatal(generation, err)
	}
	if err := persistence.ApplyMigrations(ctx, db, fs); err != nil {
		t.Fatal(err)
	}
	grant, err := apps.Authenticate(ctx, issued.Token)
	if err != nil || grant.Generation != generation || grant.CredentialEpoch != node {
		t.Fatal(grant, err)
	}
	if out, err := repo.ProgramState(ctx, signals.Program{NodeID: node, Generation: 1}, "", 0, 0); err != nil || out.State != nil {
		t.Fatal("replayed stale state after rollback", out, err)
	}
}
