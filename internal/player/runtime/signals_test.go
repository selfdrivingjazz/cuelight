package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
)

type signalController struct {
	*fakeController
	polls chan client.SignalExchange
	pages chan client.SignalPage
}

func (c signalController) ExchangeSignals(ctx context.Context, x client.SignalExchange) (client.SignalPage, error) {
	select {
	case c.polls <- x:
	case <-ctx.Done():
		return client.SignalPage{}, ctx.Err()
	}
	select {
	case page := <-c.pages:
		return page, nil
	case <-ctx.Done():
		return client.SignalPage{}, ctx.Err()
	}
}

func (c signalController) next(t *testing.T) client.SignalExchange {
	t.Helper()
	select {
	case poll := <-c.polls:
		return poll
	case <-time.After(time.Second):
		t.Fatal("no signal exchange")
		return client.SignalExchange{}
	}
}

type slideRenderer struct {
	*fakeRenderer
	report renderer.StateReporter
	page   int
}

func (s *slideRenderer) BindSignals(_ context.Context, _ renderer.Candidate, report renderer.StateReporter) renderer.SignalHandler {
	s.report = report
	return func(_ context.Context, signal client.Signal) (string, map[string]any) {
		s.page++
		report(map[string]any{"page": s.page}, signal.ID)
		return "accepted", map[string]any{"target": s.page}
	}
}

func TestSignalsFollowCommittedRenderer(t *testing.T) {
	h := newHarness(t, []byte("slide"), DeliveryStream)
	source := signalController{h.controller, make(chan client.SignalExchange), make(chan client.SignalPage, 1)}
	h.runtime.deps.Controller = source
	active := &slideRenderer{fakeRenderer: h.renderer}
	inactive := &slideRenderer{fakeRenderer: &fakeRenderer{}}
	h.runtime.deps.Renderer = &renderer.Composite{Media: active, Web: inactive}
	defer h.runtime.stopSignals()
	if err := h.runtime.Reconcile(t.Context(), h.assignment(1, DeliveryStream)); err != nil {
		t.Fatal(err)
	}
	source.next(t)
	const id = "33333333-3333-4333-8333-333333333333"
	signal := client.Signal{ID: id, Generation: 1, Type: "slides.next", ExpiresAt: time.Now().Add(time.Minute)}
	for range 2 {
		source.pages <- client.SignalPage{Generation: 1, Signal: &signal}
		x := source.next(t)
		if x.Ack == nil || x.Ack.ID != id || x.Ack.Result != "accepted" || string(x.Ack.Status) != `{"target":1}` || string(x.State) != `{"page":1}` || x.CausedBy != id {
			t.Fatalf("wrong ack or duplicate execution: %+v", x)
		}
	}
	// Local input interrupts the held exchange, keeping the unconfirmed
	// acknowledgement but dropping the cause. An identical heartbeat is stable.
	active.report(map[string]any{"page": 9}, "")
	local := source.next(t)
	if local.CausedBy != "" || local.Ack == nil || string(local.State) != `{"page":9}` {
		t.Fatalf("lost state change: %+v", local)
	}
	source.pages <- client.SignalPage{Generation: 1}
	if heartbeat := source.next(t); heartbeat.Seq != local.Seq || heartbeat.Ack != nil {
		t.Fatalf("unexpected heartbeat: %+v", heartbeat)
	}
	if err := h.runtime.Reconcile(t.Context(), h.assignment(2, DeliveryStream)); err != nil {
		t.Fatal(err)
	}
	if x := source.next(t); x.Generation != 2 || x.State != nil || x.Ack != nil {
		t.Fatalf("new generation inherited a report: %+v", x)
	}
	source.pages <- client.SignalPage{Generation: 2, Signal: &signal}
	source.next(t)
	expired := signal
	expired.Generation, expired.ExpiresAt = 2, time.Now().Add(-time.Second)
	source.pages <- client.SignalPage{Generation: 2, Signal: &expired}
	x := source.next(t)
	if x.Ack == nil || x.Ack.Result != "ignored" || active.page != 1 || inactive.report != nil {
		t.Fatal("expired or wrong-generation signal reached a renderer")
	}
}

func TestNoImplicitHandlerOrAppHostConsumption(t *testing.T) {
	h := newHarness(t, []byte("video"), DeliveryStream)
	source := signalController{h.controller, make(chan client.SignalExchange), make(chan client.SignalPage, 1)}
	h.runtime.deps.Controller = source
	defer h.runtime.stopSignals()
	if err := h.runtime.Reconcile(t.Context(), h.assignment(1, DeliveryStream)); err != nil {
		t.Fatal(err)
	}
	source.next(t)
	source.pages <- client.SignalPage{Generation: 1, Signal: &client.Signal{ID: "test", Generation: 1, Type: "other", ExpiresAt: time.Now().Add(time.Minute)}}
	if x := source.next(t); x.Ack == nil || x.Ack.Result != "unsupported" {
		t.Fatal("missing unsupported receipt")
	}
	h.runtime.stopSignals()
	h.runtime.syncSignals(t.Context(), 2, renderer.Candidate{Kind: "web", AppAccess: true}, nil)
	if h.runtime.signals != nil {
		t.Fatal("host opened a second consumer for an app-access assignment")
	}
}
