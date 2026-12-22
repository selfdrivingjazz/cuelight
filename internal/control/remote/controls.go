package remote

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// A lease also clears the phone after an abrupt page close or a lost network.
const controlLease = 65 * time.Second

var (
	ErrStale   = errors.New("controls have changed")
	identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,48}$`)
	revisionID = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
)

type ControlSet struct {
	Version int      `json:"version"`
	Title   string   `json:"title"`
	Status  string   `json:"status,omitempty"`
	Widgets []Widget `json:"widgets"`
}

type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type Widget struct {
	ID        string   `json:"id"`
	Type      string   `json:"type"`
	Label     string   `json:"label"`
	Options   []Option `json:"options,omitempty"`
	Min       *float64 `json:"min,omitempty"`
	Max       *float64 `json:"max,omitempty"`
	Step      *float64 `json:"step,omitempty"`
	MaxLength *int     `json:"maxLength,omitempty"`
	Value     any      `json:"value,omitempty"`
}

type ControlSnapshot struct {
	ChoiceRevision int64       `json:"choiceRevision,omitempty"`
	Override       bool        `json:"override,omitempty"`
	Revision       string      `json:"revision"`
	Controls       *ControlSet `json:"controls"`
}

// An interrupted app keeps its own revision so its widgets still round-trip.
func (v *session) interruptionRevision(generation int64) string {
	if v.controls.Controls != nil {
		return v.controls.Revision
	}
	return "active_interruption_" + strconv.FormatInt(generation, 10)
}

func label(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= limit
}

func (set *ControlSet) valid() bool {
	if set.Version != 1 || !label(set.Title, 64) || utf8.RuneCountInString(set.Status) > 240 || len(set.Widgets) < 1 || len(set.Widgets) > 16 {
		return false
	}
	seen := make(map[string]bool, len(set.Widgets))
	for _, w := range set.Widgets {
		if seen[w.ID] || !identifier.MatchString(w.ID) || !label(w.Label, 80) {
			return false
		}
		seen[w.ID] = true
		if w.Type != "range" && (w.Min != nil || w.Max != nil || w.Step != nil) || w.Type != "text" && w.MaxLength != nil || w.Type != "select" && w.Type != "choice" && w.Options != nil {
			return false
		}
		switch w.Type {
		case "select", "choice":
			if len(w.Options) < 1 || len(w.Options) > 16 {
				return false
			}
			ids := make(map[string]bool, len(w.Options))
			for _, opt := range w.Options {
				if ids[opt.ID] || !identifier.MatchString(opt.ID) || !label(opt.Label, 80) {
					return false
				}
				ids[opt.ID] = true
			}
		case "text":
			if w.MaxLength == nil || *w.MaxLength < 1 || *w.MaxLength > 256 {
				return false
			}
		case "range":
			if w.Min == nil || w.Max == nil || w.Step == nil || *w.Min < -1e6 || *w.Max > 1e6 || *w.Max <= *w.Min || *w.Step < 0.000001 || *w.Step > *w.Max-*w.Min || (*w.Max-*w.Min) / *w.Step > 1e6 {
				return false
			}
		}
		if w.Type == "button" || w.Type == "choice" {
			if w.Value != nil {
				return false
			}
		} else if !w.accepts(w.Value) {
			return false
		}
	}
	return true
}

func (w Widget) accepts(value any) bool {
	switch w.Type {
	case "button":
		return value == true
	case "toggle":
		_, ok := value.(bool)
		return ok
	case "choice", "select":
		id, ok := value.(string)
		for _, opt := range w.Options {
			if ok && opt.ID == id {
				return true
			}
		}
	case "range":
		v, ok := value.(float64)
		if !ok || v < *w.Min || v > *w.Max {
			return false
		}
		n := (v - *w.Min) / *w.Step
		return math.Abs(n-math.Round(n)) <= 1e-7
	case "text":
		s, ok := value.(string)
		return ok && utf8.RuneCountInString(s) <= *w.MaxLength
	}
	return false
}

func (v *session) replaceControls(next ControlSnapshot) {
	v.controls = next
	close(v.changed)
	v.changed = make(chan struct{})
}

func (v *session) expireControls(now time.Time, current int64) {
	if v.controls.Controls != nil && (current != v.controlGeneration || !now.Before(v.controlExpiry)) {
		v.replaceControls(ControlSnapshot{})
	}
}

func (v *session) validateControl(event Event) error {
	if v.controls.Controls == nil || event.Revision != v.controls.Revision {
		return ErrStale
	}
	for _, widget := range v.controls.Controls.Widgets {
		if widget.ID == event.ControlID && widget.accepts(event.Value) {
			return nil
		}
	}
	return ErrInvalid
}

// SetControls is called only with the authenticated app grant's screen and generation.
func (s *Service) SetControls(ctx context.Context, nodeID string, generation int64, next ControlSnapshot) error {
	if !revisionID.MatchString(next.Revision) || next.Controls != nil && !next.Controls.valid() {
		return ErrInvalid
	}
	session, err := s.AppSession(ctx, nodeID)
	if err != nil {
		return err
	}
	if _, err := s.currentPolicy(ctx, nodeID, generation, generation); err != nil {
		return err
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	v := s.sessions[session.ID]
	if v == nil || v.generation > generation || v.controlGeneration > generation {
		return ErrSessionMissing
	}
	v.expireControls(s.Now(), generation)
	if next.Controls == nil {
		// A pagehide request can arrive after a replacement has registered.
		if v.controls.Controls != nil && next.Revision != v.controls.Revision {
			return ErrStale
		}
		next = ControlSnapshot{}
	}
	if v.controls.Revision == next.Revision {
		if !reflect.DeepEqual(v.controls.Controls, next.Controls) {
			return ErrInvalid
		}
	} else {
		v.replaceControls(next)
	}
	v.controlGeneration = generation
	v.controlExpiry = s.Now().Add(controlLease)
	return nil
}

// ReadControls waits on a separate channel so pointer traffic does not wake phones.
func (s *Service) ReadControls(ctx context.Context, id, token, after string, wait time.Duration) (ControlSnapshot, error) {
	if wait < 0 || wait > 25*time.Second || after != "" && !revisionID.MatchString(after) {
		return ControlSnapshot{}, ErrInvalid
	}
	hash := sha256.Sum256([]byte(token))
	for {
		s.mutex.Lock()
		v := s.sessions[id]
		if v == nil {
			s.mutex.Unlock()
			return ControlSnapshot{}, ErrSessionMissing
		}
		if !v.authorized(hash) {
			s.mutex.Unlock()
			return ControlSnapshot{}, ErrUnauthorized
		}
		generation := v.generation
		s.mutex.Unlock()
		policy, current, err := s.Policies.RemotePolicy(ctx, v.nodeID, generation)
		if err != nil {
			return ControlSnapshot{}, err
		}
		if !policy.Enabled {
			return ControlSnapshot{}, ErrDisabled
		}
		s.mutex.Lock()
		now := s.Now()
		if v != s.sessions[id] || !now.Before(v.expiresAt) {
			s.mutex.Unlock()
			return ControlSnapshot{}, ErrExpired
		}
		if v.generation != generation {
			s.mutex.Unlock()
			continue
		}
		v.expireControls(now, current)
		page, changed := v.controls, v.changed
		page.Override = policy.Override
		page.ChoiceRevision = policy.ChoiceRevision
		if page.Override {
			page.Revision = v.interruptionRevision(current)
		}
		// Assignments can change outside this process, without closing changed.
		wait = min(wait, v.expiresAt.Sub(now), 3*time.Second)
		if page.Controls != nil {
			wait = min(wait, v.controlExpiry.Sub(now))
		}
		s.mutex.Unlock()
		if wait <= 0 || page.Revision != after {
			return page, nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ControlSnapshot{}, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
		wait = 0
	}
}
