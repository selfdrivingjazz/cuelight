// Package signals defines the assignment-scoped program mailbox. Only the
// program interprets payload, status and state.
package signals

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

var ErrStale = errors.New("program assignment changed")
var Type = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,95}$`)
var id = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

type Exchange struct {
	Generation  int64             `json:"generation"`
	Seq         int64             `json:"seq"`
	State       json.RawMessage   `json:"state"`
	CausedBy    string            `json:"causedBy"`
	Ack         *client.SignalAck `json:"ack"`
	WaitSeconds int               `json:"waitSeconds"`
}

func (x Exchange) Valid() bool {
	if x.WaitSeconds < 0 || x.WaitSeconds > 10 || x.Generation < 0 || x.Seq < 0 || x.Seq > 1<<53-1 {
		return false
	}
	if (x.State != nil) != (x.Seq != 0) || x.State != nil && (len(x.State) > 8192 || x.State[0] != '{') || x.CausedBy != "" && (x.State == nil || !id.MatchString(x.CausedBy)) {
		return false
	}
	if a := x.Ack; a != nil {
		if !id.MatchString(a.ID) || a.Status != nil && (len(a.Status) > 4096 || a.Status[0] != '{') {
			return false
		}
		switch a.Result {
		case "accepted", "ignored", "unsupported", "failed":
		default:
			return false
		}
	}
	return true
}

type Program struct {
	ChoiceRevision int64  `json:"choiceRevision"`
	App            bool   `json:"-"`
	Node           string `json:"node"`
	NodeID         string `json:"nodeId"`
	Generation     int64  `json:"generation"`
	MediaID        string `json:"mediaId,omitempty"`
}

type Snapshot struct {
	Program
	SignalID string            `json:"signalId,omitempty"`
	Delivery string            `json:"delivery"`
	Ack      *client.SignalAck `json:"ack,omitempty"`
	State    json.RawMessage   `json:"state,omitempty"`
	Seq      int64             `json:"seq,omitempty"`
	CausedBy string            `json:"causedBy,omitempty"`
}

// Wait uses short reads like assignment polling. Never keep a transaction or
// connection open across a wait; a different control process may write the row.
func Wait(ctx context.Context, wait time.Duration, read func() (bool, error)) error {
	end := time.Now().Add(wait)
	var timer *time.Timer
	for {
		done, err := read()
		left := time.Until(end)
		if done || err != nil || left <= 0 {
			return err
		}
		interval := min(left, 200*time.Millisecond)
		if timer == nil {
			timer = time.NewTimer(interval)
			defer timer.Stop()
		} else {
			timer.Reset(interval)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}
