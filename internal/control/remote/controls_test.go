package remote

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestControlSchemaAndValues(t *testing.T) {
	const options = `"options":[{"id":"west","label":"West"}]`
	for _, tc := range []struct {
		widget    string
		good, bad any
	}{
		{`"type":"button"`, true, false},
		{`"type":"toggle","value":true`, false, 1.0},
		{`"type":"choice",` + options, "west", "east"},
		{`"type":"select","value":"west",` + options, "west", true},
		{`"type":"range","min":-2,"max":2,"step":0.1,"value":0`, 0.3, 0.35},
		{`"type":"text","maxLength":2,"value":""`, "水星", "abc"},
	} {
		var widget Widget
		if err := json.Unmarshal([]byte(`{"id":"go","label":"Go",`+tc.widget+`}`), &widget); err != nil {
			t.Fatal(err)
		}
		set := ControlSet{Version: 1, Title: "Demo", Widgets: []Widget{widget}}
		if !set.valid() || !widget.accepts(tc.good) || widget.accepts(tc.bad) {
			t.Errorf("unexpected validation for %s", tc.widget)
		}
		set.Widgets = append(set.Widgets, widget)
		if set.valid() {
			t.Error("duplicate widget ID accepted")
		}
	}
	for _, bad := range []string{`"type":"html"`, `"type":"button","value":true`, `"type":"toggle","value":"false"`, `"type":"range","min":0,"max":10,"step":0,"value":1`, `"type":"choice","options":[]`, `"type":"choice","options":[{"id":"a","label":"A"},{"id":"a","label":"B"}]`, `"type":"select","value":"east",` + options, `"type":"text","value":"abc","maxLength":257`, `"type":"button","options":[]`} {
		var widget Widget
		if err := json.Unmarshal([]byte(`{"id":"go","label":"Go",`+bad+`}`), &widget); err != nil {
			t.Fatal(err)
		}
		if (&ControlSet{Version: 1, Title: "Demo", Widgets: []Widget{widget}}).valid() {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestPhoneControlsFollowAssignmentNotPhoneLifetime(t *testing.T) {
	now := time.Unix(1000, 0)
	ctx := context.Background()
	h := &history{remote: []bool{true}}
	s := &Service{Policies: h, PublicURL: "https://control.example", Now: func() time.Time { return now }}
	phone, err := s.Link(ctx, "screen")
	if err != nil {
		t.Fatal(err)
	}
	read := func(want string) {
		t.Helper()
		got, err := s.ReadControls(ctx, phone.ID, phone.Token, "", 0)
		if err != nil || got.Revision != want || (got.Controls == nil) != (want == "") {
			t.Fatalf("phone got %+v %v, want revision %q", got, err, want)
		}
	}
	if _, err := s.ReadControls(ctx, phone.ID, "invalid", "", 0); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing phone authorization: %v", err)
	}
	snapshot := ControlSnapshot{Revision: "room-one-revision", Controls: &ControlSet{Version: 1, Title: "Dungeon", Widgets: []Widget{{ID: "go", Label: "Go", Type: "button"}}}}
	set := func(gen int64) {
		t.Helper()
		if err := s.SetControls(ctx, "screen", gen, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	read("")
	set(1)
	read(snapshot.Revision)
	action := Event{Sequence: 1, Type: "control", Revision: snapshot.Revision, ControlID: "go", Value: true}
	post := func(want error) {
		t.Helper()
		if err := s.Post(ctx, phone.ID, phone.Token, action); !errors.Is(err, want) {
			t.Fatalf("post error: %v, want %v", err, want)
		}
	}
	post(nil)
	page, err := s.Poll(ctx, "screen", phone.ID, 0, 0)
	if err != nil || len(page.Events) != 1 || page.Events[0].Value != true || page.Events[0].Revision != action.Revision {
		t.Fatalf("poll %+v %v", page, err)
	}
	action.Value = "true"
	post(ErrInvalid)
	action.Value = true
	snapshot.Revision = "room-two-revision"
	set(1)
	post(ErrStale)
	if err := s.SetControls(ctx, "screen", 1, ControlSnapshot{Revision: action.Revision}); !errors.Is(err, ErrStale) {
		t.Fatalf("late frame cleanup erased its successor: %v", err)
	}
	read(snapshot.Revision)
	action.Revision = snapshot.Revision
	replacement := *snapshot.Controls
	replacement.Title = "New"
	if err := s.SetControls(ctx, "screen", 1, ControlSnapshot{Revision: snapshot.Revision, Controls: &replacement}); !errors.Is(err, ErrInvalid) {
		t.Fatal("mutated a live revision")
	}
	h.remote = append(h.remote, true)
	read("")
	post(ErrStale)
	if err := s.SetControls(ctx, "screen", 1, snapshot); !errors.Is(err, ErrDisabled) {
		t.Fatalf("stale grant accepted: %v", err)
	}
	if _, err := s.Create(ctx, "screen", 2); err != nil {
		t.Fatal(err)
	}
	snapshot.Revision = strings.Repeat("a", 16)
	set(2)
	read(snapshot.Revision)
	now = now.Add(controlLease)
	read("")
	set(2)
	snapshot.Controls = nil
	set(2)
	read("")
	h.remote = append(h.remote, false)
	if _, err := s.ReadControls(ctx, phone.ID, phone.Token, "", 0); !errors.Is(err, ErrDisabled) {
		t.Fatalf("remote off: %v", err)
	}
}
