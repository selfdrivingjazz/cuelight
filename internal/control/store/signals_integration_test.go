package store

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/persistence"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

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
	exec(`INSERT INTO node_signals (node_id,assignment_id,id,type,payload,expires_at) VALUES ($1,$2,$3,'slides.next','{"delta":1}',now()+interval '45 seconds')`, node, assignment.ID, id)
	if _, err := repo.ExchangeSignals(ctx, node, "", signals.Exchange{Generation: 1}); !errors.Is(err, signals.ErrStale) {
		t.Fatal("renderer could consume an app signal", err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 2}); !errors.Is(err, signals.ErrStale) {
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
		cmd, err := repo.ExchangeSignals(ctx, node, app.ID, x)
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
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, x); !errors.Is(err, signals.ErrStale) {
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
	assigned := put("non-app-activation-123456789", `{"mediaId":"`+app.ID+`","expectedGeneration":0}`)
	if _, err := db.Exec(`UPDATE media SET app_access=false WHERE id=$1`, app.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO node_signals(node_id,assignment_id,id,type,payload,expires_at) VALUES($1,$2,gen_random_uuid(),'slides.next','{}',now()+interval '45 seconds')`, node, assigned.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1}); !errors.Is(err, signals.ErrStale) {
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
	if _, err := repo.ExchangeSignals(ctx, node, app.ID, signals.Exchange{Generation: 1, Seq: 1, State: json.RawMessage(`{"slide":3}`)}); err != nil {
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
	grant, err := apps.Authenticate(ctx, issued.Token)
	if err != nil || grant.Generation != 1 {
		t.Fatal(grant, err)
	}
	if err := persistence.ApplyMigrations(ctx, db, fs); err != nil {
		t.Fatal(err)
	}
	if out, err := repo.ProgramState(ctx, signals.Program{NodeID: node, Generation: 1}, "", 0, 0); err != nil || out.State != nil {
		t.Fatal("replayed stale state after rollback", out, err)
	}
}
