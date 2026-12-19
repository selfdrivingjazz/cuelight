package software

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	piBytesPerSecond = 512 << 10
	piBurst          = 32 << 10
	piIdle           = 2 * time.Minute
	piTrialReserve   = 3 * time.Minute
)

// PiRollout is shared by assignment polls and mirror requests on one control
// server. Targets survive a restart in the database; only live players queue.
type PiRollout struct {
	spec       string
	zone       *time.Location
	start, end int // local minutes since midnight
	limit      *rate.Limiter

	mu      sync.Mutex
	waiting []piWaiter
	owner   string
	active  bool
	expires time.Time
	cutoff  time.Time
}

type piWaiter struct {
	node string
	seen time.Time
}

// NewPiRollout enables a daily, same-day powered quiet interval. Empty
// configuration leaves installations without scheduled Pi updates unchanged.
func NewPiRollout(spec string) (*PiRollout, error) {
	if spec == "" {
		return nil, nil
	}
	name, window, _ := strings.Cut(spec, ",")
	first, last, _ := strings.Cut(window, "-")
	start, errStart := time.Parse("15:04", first)
	end, errEnd := time.Parse("15:04", last)
	zone, errZone := time.LoadLocation(name)
	if name == "" || errZone != nil || errStart != nil || errEnd != nil || end.Sub(start) < 10*time.Minute {
		return nil, errors.New("expected Zone,HH:MM-HH:MM with at least 10 minutes on one day")
	}
	return &PiRollout{
		spec: spec, zone: zone, start: start.Hour()*60 + start.Minute(), end: end.Hour()*60 + end.Minute(),
		limit: rate.NewLimiter(piBytesPerSecond, piBurst),
	}, nil
}

// offer grants the next polling player an exclusive turn. Polling alone never
// renews a turn: a failed install or a powered-off screen must not block others.
func (p *PiRollout) offer(node string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().In(p.zone)
	// The cutoff stops downloads, not the two-minute reservation following
	// the last transfer. Even a timed-out transfer needs the full stagger.
	if !p.active && !now.Before(p.expires) {
		p.owner = ""
	}
	if p.owner == node && now.Before(p.cutoff) {
		return true
	}
	// Players keep polling for assignments outside maintenance hours. Use
	// those heartbeats to retain queue order across windows, not to grant
	// a new turn to whichever screen happens to poll first at opening.
	p.waiting = slices.DeleteFunc(p.waiting, func(w piWaiter) bool { return now.Sub(w.seen) >= piIdle })
	i := slices.IndexFunc(p.waiting, func(w piWaiter) bool { return w.node == node })
	if i < 0 {
		i = len(p.waiting)
		p.waiting = append(p.waiting, piWaiter{node: node})
	}
	p.waiting[i].seen = now
	if p.owner != "" || i != 0 || now.Hour()*60+now.Minute() < p.start {
		return false
	}
	deadline := time.Date(now.Year(), now.Month(), now.Day(), p.end/60, p.end%60, 0, 0, p.zone).Add(-piTrialReserve)
	if !now.Before(deadline) {
		return false
	}
	p.waiting = p.waiting[1:]
	p.owner, p.expires = node, now.Add(piIdle)
	// Give a very slow or repeatedly interrupted link another turn later.
	p.cutoff = deadline
	if turn := now.Add(15 * time.Minute); turn.Before(deadline) {
		p.cutoff = turn
	}
	return true
}

// Recheck on every request, including retries from old players holding a
// previous assignment. Downloads interrupted at cutoff resume with Range.
func (p *PiRollout) serve(w http.ResponseWriter, r *http.Request, next http.Handler, node string, pending bool) {
	p.mu.Lock()
	now := time.Now()
	if !pending || p.owner != node || p.active || !now.Before(p.expires) || !now.Before(p.cutoff) {
		p.mu.Unlock()
		w.Header().Set("Retry-After", "60")
		writeProblem(w, http.StatusTooManyRequests, "waiting for the next software update slot")
		return
	}
	p.active = true
	deadline := p.cutoff
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.active = false
		p.expires = time.Now().Add(piIdle)
		p.mu.Unlock()
	}()
	// A disconnected reader can stall a socket write past the context
	// deadline. Bound the write itself so the next screen can take its turn.
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	w.Header().Set("X-Cuelight-Update-Until", deadline.UTC().Format(time.RFC3339))
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	next.ServeHTTP(p.throttle(w, ctx), r.WithContext(ctx))
}

// Limit writes, not reads on the Pi: TCP buffering must not turn four fresh
// updates into an uncapped burst. Explicit pre-enrollment seeds share the cap.
func (p *PiRollout) throttle(w http.ResponseWriter, ctx context.Context) http.ResponseWriter {
	return &pacedWriter{ResponseWriter: w, ctx: ctx, limit: p.limit}
}

type pacedWriter struct {
	http.ResponseWriter
	ctx   context.Context
	limit *rate.Limiter
}

func (w *pacedWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		size := min(len(data), piBurst)
		if err := w.limit.WaitN(w.ctx, size); err != nil {
			return written, err
		}
		n, err := w.ResponseWriter.Write(data[:size])
		written += n
		if err != nil {
			return written, err
		}
		data = data[n:]
	}
	return written, nil
}
