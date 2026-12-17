package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
)

func TestPostgresRemoteSessionIsRestoredAfterControlRestart(t *testing.T) {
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
	guide, _, err := repository.CreateWebMedia(ctx, media.Mutation{ActorID: actorID}, media.Media{ID: "00000000-0000-4000-8000-000000000313", URL: "https://apps.example/guide", Title: "Guide", AppAccess: true})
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
	tuning := &remote.Tuning{}
	app := appaccess.NewAppHandler(appaccess.AppDependencies{Service: apps, Remote: sessions, Tuning: tuning})
	t.Run("app tuning needs the screen token and no phone session", func(t *testing.T) {
		target := remote.Screen{NodeID: nodeID, MediaID: guide.ID, Generation: assigned.DesiredGeneration}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		tuning.Tune(cancelled, target, remote.Command{ID: "command", Key: "ChannelDown"})
		for _, tc := range []struct {
			token, body string
			status      int
		}{{"bad", `{"state":"guide"}`, 401}, {appToken.Token, `{"state":"playing"}`, 400}, {appToken.Token, `{"state":"guide"}`, 200}} {
			req := httptest.NewRequest(http.MethodPost, "/app/remote/tuning", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.token)
			w := httptest.NewRecorder()
			app.ServeHTTP(w, req)
			if w.Code != tc.status || strings.Contains(w.Body.String(), "ChannelDown") != (w.Code == 200) {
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
		request := httptest.NewRequest(http.MethodPost, "/remote/sessions/"+sessionID+"/events", strings.NewReader(`{"sequence":1,"type":"key","key":"Enter"}`))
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
