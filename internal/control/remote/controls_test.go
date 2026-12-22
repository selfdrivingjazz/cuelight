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

func TestDelayedGuideNavigationCannotControlReplacementVideo(t *testing.T) {
	ctx := t.Context()
	h := &policies{Policy{Enabled: true, Cable: true, ChoiceRevision: 7}}
	s := &Service{Policies: h, PublicURL: "https://control.example"}
	phone, err := s.Create(ctx, "screen", 1)
	if err != nil {
		t.Fatal(err)
	}
	guide, err := s.ReadControls(ctx, phone.ID, phone.Token, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	post := func(key string, revision int64) error {
		return s.Post(ctx, phone.ID, phone.Token, Event{Sequence: 1, Type: "key", Key: key, ChoiceRevision: revision})
	}
	if err := post("Enter", 0); !errors.Is(err, ErrStale) {
		t.Fatalf("unversioned guide selection: %v", err)
	}
	h.policy = Policy{Enabled: true, Override: true, ChoiceRevision: 8}
	for _, key := range []string{"Enter", "Escape", "Backspace"} {
		if err := post(key, guide.ChoiceRevision); !errors.Is(err, ErrStale) {
			t.Fatalf("delayed guide %s: %v", key, err)
		}
	}
	for _, revision := range []int64{0, 8} {
		if err := post("Enter", revision); err != nil {
			t.Fatalf("video navigation at revision %d: %v", revision, err)
		}
	}
	page, err := s.Poll(ctx, "screen", phone.ID, 0, 0)
	if err != nil || len(page.Events) != 2 || page.Events[0].ChoiceRevision != 0 || page.Events[1].ChoiceRevision != 8 {
		t.Fatal("unexpected keys delivered to video", page, err)
	}
}

func TestPhoneControlsDuringInterruption(t *testing.T) {
	ctx := t.Context()
	s := &Service{Policies: policies{Policy{Enabled: true, Override: true, ChoiceRevision: 3}}, PublicURL: "https://control.example"}
	phone, err := s.Create(ctx, "screen", 2)
	if err != nil {
		t.Fatal(err)
	}
	app := ControlSnapshot{Revision: "scoreboard-action-1", Controls: &ControlSet{Version: 1, Title: "Score", Widgets: []Widget{{ID: "goal", Label: "Goal", Type: "button"}}}}
	if err := s.SetControls(ctx, "screen", 2, app); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.ReadControls(ctx, phone.ID, phone.Token, "", 0)
	if err != nil || !snapshot.Override || snapshot.ChoiceRevision != 3 || snapshot.Controls != app.Controls || snapshot.Revision != app.Revision {
		t.Fatal("missing app controls or return action", snapshot, err)
	}
	inputs := []Event{
		{Type: "key", Key: "Mute"}, {Type: "key", Key: "ArrowRight"}, {Type: "key", Key: "Enter"},
		{Type: "text", Text: "score"}, {Type: "pointer", X: .5, Y: .2, State: "click"}, {Type: "wheel", DeltaY: 2},
		{Type: "control", Revision: snapshot.Revision, ControlID: "goal", Value: true},
	}
	for i, event := range inputs {
		event.Sequence = int64(i + 1)
		if err := s.Post(ctx, phone.ID, phone.Token, event); err != nil {
			t.Fatal(event.Type, err)
		}
	}
	for _, event := range []Event{
		{Sequence: 8, Type: "clear_override", Revision: snapshot.Revision, ChoiceRevision: 2},
		{Sequence: 9, Type: "control", Revision: "previous-scoreboard", ControlID: "goal", Value: true},
		{Sequence: 10, Type: "key", Key: "ChannelUp", ChoiceRevision: 2},
	} {
		if !errors.Is(s.Post(ctx, phone.ID, phone.Token, event), ErrStale) {
			t.Fatal("accepted stale input", event.Type)
		}
	}
	page, err := s.Poll(ctx, "screen", phone.ID, 0, 0)
	if err != nil || len(page.Events) != len(inputs) {
		t.Fatal("wrong delivered inputs", page, err)
	}
	for i, event := range page.Events {
		event.Sequence = 0
		if event != inputs[i] {
			t.Fatal("changed input", event)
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
