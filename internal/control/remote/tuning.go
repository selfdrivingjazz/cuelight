package remote

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Tuning is separate from phone credentials and their replay buffer. One
// outstanding command per screen survives app startup, not a reassignment.
type Tuning struct {
	mu      sync.Mutex
	screens map[string]*screen
}

type Screen struct {
	NodeID, MediaID string
	Generation      int64
}

type Command struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	ChannelID string `json:"channelId,omitempty"`
}

type Channel struct {
	ID     string `json:"id"`
	Number int    `json:"number"`
	Name   string `json:"name"`
}

type Report struct {
	State    string   `json:"state"`
	Channel  *Channel `json:"channel,omitempty"`
	Program  string   `json:"program,omitempty"`
	Ack      string   `json:"ack,omitempty"`
	Rejected bool     `json:"rejected,omitempty"`
}

func (r Report) Valid() bool {
	if len(r.Ack) > 64 || len(r.Program) > 2048 || r.Rejected && r.Ack == "" {
		return false
	}
	switch r.State {
	case "guide":
		return r.Channel == nil && r.Program == ""
	case "error":
		if r.Channel == nil {
			return r.Program == ""
		}
	case "opening", "playing":
	default:
		return false
	}
	c := r.Channel
	return c != nil && len(c.ID) > 0 && len(c.ID) <= 80 && c.Number >= 1 && c.Number <= 9999 && len(c.Name) <= 512 && strings.TrimSpace(c.Name) != ""
}

type screen struct {
	Screen
	report                     Report
	seen, legacyUntil, expires time.Time
	command                    Command
	changed                    chan struct{}
}

func (s *screen) notify() { close(s.changed); s.changed = make(chan struct{}) }

func (t *Tuning) screen(target Screen) *screen {
	s := t.screens[target.NodeID]
	if s != nil && s.Generation > target.Generation {
		return nil
	}
	if s == nil || s.Screen != target {
		if s != nil {
			s.notify()
		}
		if t.screens == nil {
			t.screens = make(map[string]*screen)
		}
		s = &screen{Screen: target, changed: make(chan struct{})}
		t.screens[target.NodeID] = s
	}
	return s
}

// An older guide advertises itself only by polling the phone stream. Don't
// infer support from the desktop version: the guide is independently served.
func (t *Tuning) LegacyPoll(target Screen) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.screen(target); s != nil {
		s.legacyUntil = time.Now().Add(35 * time.Second)
		s.notify()
	}
}

func (s *screen) current() Report {
	if time.Since(s.seen) < 25*time.Second {
		return s.report
	}
	if time.Now().Before(s.legacyUntil) {
		return Report{State: "unsupported"}
	}
	return Report{State: "unknown"}
}

func (t *Tuning) Current(target Screen) Report {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.screens[target.NodeID]; s != nil && s.Screen == target {
		return s.current()
	}
	return Report{State: "unknown"}
}

// Exchange receives actual guide state (including local and phone changes)
// and long-polls for the next command. Re-deliver until the app acknowledges.
func (t *Tuning) Exchange(ctx context.Context, target Screen, report Report) (*Command, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.screen(target)
	if s == nil {
		return nil, ErrStale
	}
	s.report, s.seen = report, time.Now()
	if report.Ack != "" && report.Ack == s.command.ID {
		s.expires = time.Time{}
	}
	s.notify()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		if t.screens[target.NodeID] != s {
			return nil, ErrStale
		}
		if time.Now().Before(s.expires) {
			cmd := s.command
			return &cmd, nil
		}
		wake := s.changed
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			t.mu.Lock()
			return nil, ctx.Err()
		case <-timer.C:
			t.mu.Lock()
			return nil, nil
		case <-wake:
			t.mu.Lock()
		}
	}
}

// Tune waits only for a matching acknowledgement. A cold app can collect the
// command after this call returns pending. A newer tune supersedes the old one.
func (t *Tuning) Tune(ctx context.Context, target Screen, cmd Command) Report {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.screen(target)
	if s == nil {
		return Report{State: "error"}
	}
	if s.current().State == "unsupported" {
		return Report{State: "unsupported"}
	}
	s.command, s.expires = cmd, time.Now().Add(45*time.Second)
	s.notify()
	for {
		if t.screens[target.NodeID] != s || s.command.ID != cmd.ID {
			return Report{State: "error"}
		}
		r := s.current()
		if r.State == "unsupported" {
			s.expires = time.Time{}
			return r
		}
		if r.Ack == cmd.ID && (r.State != "opening" || r.Rejected) {
			return r
		}
		wake := s.changed
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			t.mu.Lock()
			if s.report.Ack == cmd.ID {
				return s.report
			}
			return Report{State: "pending"}
		case <-wake:
			t.mu.Lock()
		}
	}
}
