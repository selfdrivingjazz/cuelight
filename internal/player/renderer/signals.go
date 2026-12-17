package renderer

import (
	"context"

	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// SignalProgram is optional. BindSignals runs after commit; ctx ends before
// the next candidate starts. Only the selected adapter sees the assignment.
// No page, zone, or phone-input session implicitly receives a signal.
type SignalProgram interface {
	BindSignals(ctx context.Context, candidate Candidate, report StateReporter) SignalHandler
}

type StateReporter func(state map[string]any, causedBy string)

// A handler must honor cancellation, including before any deferred work. The
// context deadline is the signal's expiry. Status describes acceptance only.
type SignalHandler func(context.Context, client.Signal) (result string, status map[string]any)

func (c *Composite) BindSignals(ctx context.Context, candidate Candidate, report StateReporter) SignalHandler {
	adapter, err := c.adapter(candidate)
	if program, ok := adapter.(SignalProgram); err == nil && ok {
		return program.BindSignals(ctx, candidate, report)
	}
	return nil
}

// The two schedule runners know when a transition completes; waiting for
// the next assignment poll would leave short items out of the state feed.
func (c *Chromium) BindSignals(_ context.Context, candidate Candidate, report StateReporter) SignalHandler {
	if candidate.Kind == release.PresentationMediaSchedule {
		c.mu.Lock()
		c.current.scheduleReport = report
		c.mu.Unlock()
	}
	return nil
}

func (m *MPV) BindSignals(_ context.Context, candidate Candidate, report StateReporter) SignalHandler {
	if candidate.Kind == release.PresentationMediaSchedule {
		m.scheduleMu.Lock()
		m.scheduleReport = report
		m.scheduleMu.Unlock()
	}
	return nil
}

func reportSchedule(report StateReporter, itemID string, err error) {
	if report == nil {
		return
	}
	state := map[string]any{"kind": release.PresentationMediaSchedule, "state": client.ContentStateOffAir}
	if err != nil {
		state["state"] = client.ContentStateStale
	} else if itemID != "" {
		state["state"], state["itemId"] = client.ContentStatePlaying, itemID
	}
	report(state, "")
}
