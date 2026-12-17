package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/player/renderer"
)

type signalSource interface {
	ExchangeSignals(context.Context, client.SignalExchange) (client.SignalPage, error)
}

type signalFeed struct {
	generation int64
	cancel     context.CancelFunc
	done       chan struct{}
	handler    renderer.SignalHandler
	unhealthy  atomic.Bool

	mu        sync.Mutex
	report    client.SignalExchange
	interrupt context.CancelFunc
}

func (r *Reconciler) stopSignals() {
	if feed := r.signals; feed != nil {
		r.signals = nil
		feed.cancel()
		<-feed.done
	}
}

// App-access documents exchange directly with their own launch grant. The
// node never polls for them, even when the app has no handler or no remote.
func (r *Reconciler) syncSignals(ctx context.Context, generation int64, candidate renderer.Candidate, current *client.CurrentContent) {
	source, ok := r.deps.Controller.(signalSource)
	if !ok || candidate.AppAccess || candidate.Kind == "" {
		return
	}
	if r.signals != nil && r.signals.generation == generation {
		r.signals.unhealthy.Store(false)
		r.signals.observe(current)
		return
	}
	r.stopSignals()
	ctx, cancel := context.WithCancel(ctx)
	feed := &signalFeed{generation: generation, cancel: cancel, done: make(chan struct{})}
	r.signals = feed
	if program, ok := r.deps.Renderer.(renderer.SignalProgram); ok {
		feed.handler = program.BindSignals(ctx, candidate, feed.publish)
	}
	feed.observe(current)
	go feed.run(ctx, source)
}

// Renderers without a custom program report observed playback, never a
// candidate (which can contain local file names, URLs or remote grants).
func (f *signalFeed) observe(current *client.CurrentContent) {
	if f.handler != nil || current == nil {
		return
	}
	state := map[string]any{"kind": current.PresentationKind, "state": current.State}
	if current.ItemID != "" {
		state["itemId"] = current.ItemID
	}
	f.publish(state, "")
}

func (f *signalFeed) publish(state map[string]any, causedBy string) {
	if state == nil {
		return
	}
	data, err := json.Marshal(state)
	if err != nil || len(data) > 8192 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.report.CausedBy == causedBy && bytes.Equal(f.report.State, data) {
		return
	}
	f.report.State, f.report.CausedBy = data, causedBy
	f.report.Seq = max(f.report.Seq+1, time.Now().UnixMilli())
	if f.interrupt != nil {
		f.interrupt()
	}
}

func (f *signalFeed) run(ctx context.Context, source signalSource) {
	defer close(f.done)
	var ack *client.SignalAck
	seen := make(map[string]signalReceipt)
	backoff := time.Second
	for ctx.Err() == nil {
		poll, interrupt := context.WithCancel(ctx)
		f.mu.Lock()
		exchange := f.report
		f.interrupt = interrupt
		f.mu.Unlock()
		exchange.Generation, exchange.Ack = f.generation, ack
		page, err := source.ExchangeSignals(poll, exchange)
		f.mu.Lock()
		f.interrupt = nil
		f.mu.Unlock()
		changed := poll.Err() != nil
		interrupt()
		if changed {
			continue // State change: retry even an unconfirmed acknowledgement.
		}
		if err != nil {
			var status *client.StatusError
			if errors.As(err, &status) && (status.StatusCode == http.StatusNotFound || status.StatusCode == http.StatusMethodNotAllowed) {
				backoff = 15 * time.Second // pre-signals control; recover inside the 45s TTL
			}
			if (systemClock{}).Sleep(ctx, backoff) != nil {
				return
			}
			backoff = nextBackoff(backoff, 15*time.Second)
			continue
		}
		backoff = time.Second
		ack = nil
		now := time.Now()
		for id, receipt := range seen {
			if !now.Before(receipt.until) {
				delete(seen, id)
			}
		}
		s := page.Signal
		if page.Generation != f.generation || s == nil || s.Generation != f.generation || s.ID == "" {
			continue
		}
		if receipt, ok := seen[s.ID]; ok {
			ack = receipt.ack
			continue
		}
		ack = f.dispatch(ctx, *s)
		if now.Before(s.ExpiresAt) {
			seen[s.ID] = signalReceipt{ack, s.ExpiresAt}
		}
	}
}

type signalReceipt struct {
	ack   *client.SignalAck
	until time.Time
}

func (f *signalFeed) dispatch(ctx context.Context, signal client.Signal) *client.SignalAck {
	ack := &client.SignalAck{ID: signal.ID, Result: "ignored"}
	ctx, cancel := context.WithDeadline(ctx, signal.ExpiresAt)
	defer cancel()
	if ctx.Err() != nil || f.unhealthy.Load() || !time.Now().Before(signal.ExpiresAt) {
		return ack
	}
	if f.handler == nil {
		ack.Result = "unsupported"
		return ack
	}
	result, status := f.handler(ctx, signal)
	switch result {
	case "accepted", "ignored", "unsupported", "failed":
		ack.Result = result
	default:
		ack.Result = "failed"
	}
	if status != nil {
		if data, err := json.Marshal(status); err == nil && len(data) <= 4096 {
			ack.Status = data
		}
	}
	return ack
}
