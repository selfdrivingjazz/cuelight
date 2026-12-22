package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/persistence"
	"github.com/selfdrivingjazz/cuelight/internal/control/playerapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
)

func remoteGuide(t *testing.T) (*Store, *sql.DB, string, media.Media, func(string, string) operatorapi.Assignment) {
	t.Helper()
	repository, db := newPostgresTestStore(t)
	ctx := context.Background()
	actorID := "00000000-0000-4000-8000-000000000311"
	nodeID := "00000000-0000-4000-8000-000000000312"
	if err := repository.EnsureActor(ctx, actorID, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO nodes (id, name, credential_state, event_epoch) VALUES ($1, 'screen', 'active', $1)`, nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO node_credentials (node_id, serial, not_after) VALUES ($1, 'serial', now() + interval '1 day')`, nodeID); err != nil {
		t.Fatal(err)
	}
	guide, _, err := repository.CreateWebMedia(ctx, media.Mutation{ActorID: actorID}, media.Media{ID: "00000000-0000-4000-8000-000000000313", URL: "https://apps.example/guide/?deployment=campus", Title: "Guide", AppAccess: true})
	if err != nil {
		t.Fatal(err)
	}
	operator := operatorapi.NewHandler(operatorapi.Dependencies{
		Auth:     targetTestAuth{actorID: actorID},
		Assigner: assignment.Service{Assignments: repository, Releases: targetTestPublisher(t, repository)},
	})
	put := func(key, body string) operatorapi.Assignment {
		t.Helper()
		request := httptest.NewRequest(http.MethodPut, "/nodes/"+nodeID+"/assignment", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("If-Match", `"generation:0"`)
		request.Header.Set("Idempotency-Key", key)
		recorder := httptest.NewRecorder()
		operator.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusCreated {
			t.Fatalf("PUT %s = %d %s", body, recorder.Code, recorder.Body.String())
		}
		var result operatorapi.Assignment
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	return repository, db, nodeID, guide, put
}

func TestPostgresLegacyAppUpgrade(t *testing.T) {
	repo, db, node, guide, put := remoteGuide(t)
	ctx := t.Context()
	put("legacy-remote-123456789", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"remoteInput":true,"showQr":true}`)
	player, err := playerapi.NewService(repo, repo, NewLocalCASReader(nil), playerapi.Limits{MaxWait: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	before, err := player.GetAssignment(ctx, node, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	apps := &appaccess.Service{Repository: repo}
	old, err := apps.Mint(ctx, node, guide.ID)
	if err != nil {
		t.Fatal(err)
	}
	renewal, err := apps.Mint(ctx, node, guide.ID)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, values ...any) {
		t.Helper()
		if _, err := db.Exec(q, values...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO node_placements (id,node_id,assignment_id,zone_id,kind,content,created_by,created_at,expires_at)
 SELECT gen_random_uuid(),node_id,id,'caption','text','{"text":"live"}',created_by,now(),now()+interval '1 hour' FROM assignments WHERE node_id=$1`, node)
	// Recreate a populated 0021 database, including overlapping renewals.
	fs := os.DirFS("../../../migrations")
	migrations, err := persistence.LoadMigrations(fs)
	if err != nil {
		t.Fatal(err)
	}
	const name = "0022_app_token_assignment.sql"
	for i := len(migrations) - 1; i >= 0 && migrations[i].Name >= name; i-- {
		exec(migrations[i].Down)
	}
	exec(`DELETE FROM cuelight_schema_migrations WHERE name>=$1`, name)
	for range 2 {
		if err := persistence.ApplyMigrations(ctx, db, fs); err != nil {
			t.Fatal(err)
		}
	}
	after, err := player.GetAssignment(ctx, node, before.ETag, 0)
	if err != nil || after.NotModified {
		t.Fatal("player did not wake", err)
	}
	a, b := after.Assignment, before.Assignment
	if a.ID == b.ID || a.DesiredGeneration != 2 || a.ReleaseID != b.ReleaseID || a.ReleaseDigest != b.ReleaseDigest || a.DeliveryMode != b.DeliveryMode || !a.RemoteInput || !a.ShowQR {
		t.Fatalf("changed presentation: %#v", a)
	}
	var text string
	if err := db.QueryRow(`SELECT content->>'text' FROM node_placements WHERE node_id=$1 AND assignment_id=$2`, node, a.ID).Scan(&text); err != nil || text != "live" {
		t.Fatal("lost placement", text, err)
	}
	app := appaccess.NewAppHandler(appaccess.AppDependencies{Service: apps, Signals: repo})
	exec(`INSERT INTO node_signals (node_id,event_epoch,assignment_id,id,type,payload,expires_at) VALUES ($1,$1,$2,gen_random_uuid(),'slides.next','{}',now()+interval '1 minute')`, node, a.ID)
	exchange := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/app/signals:exchange", strings.NewReader(`{"state":{"slide":1},"seq":1,"waitSeconds":0}`))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		return w
	}
	for _, legacy := range []string{old.Token, renewal.Token} {
		if w := exchange(legacy); w.Code != 401 {
			t.Fatal("legacy token accepted", w.Code)
		}
	}
	// An authenticated player uses its existing credential, not a legacy app renewal.
	mint := appaccess.NewPlayerHandler(apps, func(*http.Request) (string, error) { return node, nil })
	w := httptest.NewRecorder()
	mint.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/player/app-tokens", strings.NewReader(`{"mediaId":"`+guide.ID+`"}`)))
	var fresh appaccess.Token
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &fresh) != nil {
		t.Fatal("player mint failed", w.Code)
	}
	if w := exchange(fresh.Token); w.Code != 200 || !strings.Contains(w.Body.String(), "slides.next") {
		t.Fatal("new token failed", w.Code)
	}
}

func TestAppChoiceWinsOverDelayedPlayback(t *testing.T) {
	repo, db, node, guide, put := remoteGuide(t)
	assigned := put("guide-choice-000001", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"remoteInput":true}`)
	ctx := t.Context()
	apps := &appaccess.Service{Repository: repo}
	token, err := apps.Mint(ctx, node, guide.ID)
	if err != nil {
		t.Fatal(err)
	}
	app := appaccess.NewAppHandler(appaccess.AppDependencies{Service: apps, Signals: repo})
	post := func(body string, status int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/app/choice", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token.Token)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != status || status == 200 && !strings.Contains(w.Body.String(), `"choiceRevision":2`) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if _, err := db.Exec(`INSERT INTO node_signals(node_id,event_epoch,assignment_id,id,type,payload,expires_at) VALUES($1,$1,$2,gen_random_uuid(),'cable.tune.v1','{"key":"Guide"}',now()+interval '1 minute')`, node, assigned.ID); err != nil {
		t.Fatal(err)
	}
	post(`{}`, 400)
	post(`{"expectedChoiceRevision":1}`, 200)
	post(`{"expectedChoiceRevision":1}`, 412)
	var withdrawn bool
	if err := db.QueryRow(`SELECT NOT EXISTS(SELECT FROM node_signals WHERE node_id=$1 AND result IS NULL)`, node).Scan(&withdrawn); err != nil || !withdrawn {
		t.Fatal("stale command survived a local selection", err)
	}
	// Mimic an import that began before that click and completed afterward.
	stale := int64(1)
	svc := assignment.Service{Assignments: repo, Releases: targetTestPublisher(t, repo)}
	for i, p := range []*ReturnPolicy{nil, {}} {
		key, err := repo.newUUID()
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: p, ExpectedChoiceRevision: &stale}), assignment.Mutation{ActorID: guide.CreatedBy, IdempotencyKey: key}, node, assignment.Target{MediaID: guide.ID, ExpectedGeneration: &stale})
		if !errors.Is(err, assignment.ErrGenerationConflict) {
			t.Fatal("late URL play replaced the choice", i, err)
		}
	}
	if current, err := apps.Authenticate(ctx, token.Token); err != nil || current.Generation != 1 || current.ChoiceRevision != 2 {
		t.Fatal(current, err)
	}
}

func TestPostgresRemoteSessionIsRestoredAfterControlRestart(t *testing.T) {
	repository, _, nodeID, guide, put := remoteGuide(t)
	ctx := context.Background()
	assigned := put("restored-remote-1-0123456789", `{"mediaId":"`+guide.ID+`","expectedGeneration":0,"remoteInput":true,"showQr":true}`)
	apps := &appaccess.Service{Repository: repository}
	appToken, err := apps.Mint(ctx, nodeID, guide.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Before the restart the guide shows the player's session.
	before := &remote.Service{Policies: repository, PublicURL: "https://control.example"}
	if _, err := before.Create(ctx, nodeID, assigned.DesiredGeneration); err != nil {
		t.Fatal(err)
	}
	stale, err := before.AppSession(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}

	// The restarted control plane starts without sessions.
	now := time.Now()
	sessions := &remote.Service{Policies: repository, PublicURL: "https://phone.example:8486", TTL: 12 * time.Hour, Now: func() time.Time { return now }}
	app := appaccess.NewAppHandler(appaccess.AppDependencies{Service: apps, Remote: sessions, Signals: repository})
	t.Run("app signals need a screen token but no phone session", func(t *testing.T) {
		if _, err := repository.db.Exec(`INSERT INTO node_signals (node_id,event_epoch,assignment_id,id,type,payload,expires_at) VALUES ($1,$1,$2,gen_random_uuid(),'slides.next','{}',now()+interval '1 minute')`, nodeID, assigned.ID); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			token, body string
			status      int
		}{{"bad", `{}`, 401}, {appToken.Token, `{"state":{}}`, 400}, {appToken.Token, `{"generation":2}`, 409}, {appToken.Token, `{"waitSeconds":0}`, 200}} {
			req := httptest.NewRequest(http.MethodPost, "/app/signals:exchange", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.token)
			w := httptest.NewRecorder()
			app.ServeHTTP(w, req)
			if w.Code != tc.status || strings.Contains(w.Body.String(), "slides.next") != (w.Code == 200) {
				t.Fatal(w.Code, w.Body.String())
			}
		}
	})
	phone := remote.NewHandler(sessions, nil)
	type eventPage struct {
		Events       []remote.Event       `json:"events"`
		NextSequence int64                `json:"nextSequence"`
		Remote       *appaccess.AppRemote `json:"remote"`
	}
	poll := func(after int64) eventPage {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/app/remote/events?after="+strconv.FormatInt(after, 10), nil)
		request.Header.Set("Authorization", "Bearer "+appToken.Token)
		recorder := httptest.NewRecorder()
		app.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("app poll = %d %s", recorder.Code, recorder.Body.String())
		}
		var page eventPage
		if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	press := func(sessionID, token string) int {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/remote/sessions/"+sessionID+"/events", strings.NewReader(`{"sequence":1,"type":"key","key":"Enter","choiceRevision":1}`))
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		phone.ServeHTTP(recorder, request)
		return recorder.Code
	}

	first := poll(0)
	if first.Remote == nil || !first.Remote.ShowQR || first.Remote.URL == stale.RemoteURL {
		t.Fatalf("guide remote after restart = %#v; want a new session's QR", first.Remote)
	}
	qr, err := url.Parse(first.Remote.URL)
	if err != nil {
		t.Fatal(err)
	}
	sessionID := strings.TrimPrefix(qr.Path, "/remote/")
	qrToken := strings.TrimPrefix(qr.Fragment, "token=")
	link, err := sessions.Link(ctx, nodeID)
	if err != nil || link.ID != sessionID {
		t.Fatalf("remote-link after restart = %#v, %v; want session %s", link, err, sessionID)
	}
	if code := press(link.ID, link.Token); code != http.StatusAccepted {
		t.Fatalf("operator link press = %d", code)
	}
	pressed := poll(first.NextSequence)
	if page := pressed; len(page.Events) != 1 || page.Events[0].Key != "Enter" || page.Remote == nil || page.Remote.URL != first.Remote.URL {
		t.Fatalf("guide poll after press = %#v", page)
	}

	// The player renewing its session keeps the guide's QR working.
	renewed, err := sessions.Create(ctx, nodeID, assigned.DesiredGeneration)
	if err != nil || renewed.ID != sessionID {
		t.Fatalf("player session = %#v, %v; want the restored session", renewed, err)
	}
	if code := press(sessionID, qrToken); code != http.StatusAccepted {
		t.Fatalf("phone that scanned the guide after the player renewed = %d", code)
	}
	if page := poll(pressed.NextSequence); len(page.Events) != 1 || page.Remote == nil || page.Remote.URL != first.Remote.URL {
		t.Fatalf("guide poll after the player renewed = %#v", page)
	}

	// A running guide sees the next session on its normal poll, without
	// waiting for the player's renewal or stranding an in-flight scan.
	now = renewed.ExpiresAt.Add(-time.Minute)
	next := poll(0)
	if next.Remote == nil || !next.Remote.ShowQR || !next.Remote.ExpiresAt.After(renewed.ExpiresAt) {
		t.Fatal("guide did not receive a fresh QR before expiry")
	}
	fresh, err := url.Parse(next.Remote.URL)
	if err != nil || fresh.Host != "phone.example:8486" || fresh.Path == qr.Path || fresh.Fragment == qr.Fragment {
		t.Fatal("expected a new phone session and token on the phone origin")
	}
	if press(sessionID, qrToken) != http.StatusAccepted {
		t.Fatal("old QR stopped working before expiry")
	}
	if page := poll(next.NextSequence); len(page.Events) != 1 || page.Remote == nil || page.Remote.URL != next.Remote.URL {
		t.Fatal("guide lost a press or changed the new QR during overlap")
	}
	now = renewed.ExpiresAt
	if press(sessionID, qrToken) != http.StatusGone {
		t.Fatal("old QR still active after its deadline")
	}
	if press(strings.TrimPrefix(fresh.Path, "/remote/"), strings.TrimPrefix(fresh.Fragment, "token=")) != http.StatusAccepted {
		t.Fatal("new QR stopped working at the old deadline")
	}

	// With remote input off nothing is restored.
	put("restored-remote-2-0123456789", `{"mediaId":"`+guide.ID+`","expectedGeneration":1,"remoteInput":false}`)
	restarted := &remote.Service{Policies: repository, PublicURL: "https://control.example"}
	if _, err := restarted.Link(ctx, nodeID); !errors.Is(err, remote.ErrSessionMissing) {
		t.Fatalf("remote-link with remote off = %v", err)
	}
	if _, err := restarted.AppSession(ctx, nodeID); !errors.Is(err, remote.ErrSessionMissing) {
		t.Fatalf("app session with remote off = %v", err)
	}
	if _, err := restarted.Link(ctx, "not-a-node"); !errors.Is(err, remote.ErrSessionMissing) {
		t.Fatalf("remote-link for an unknown node = %v", err)
	}
}
