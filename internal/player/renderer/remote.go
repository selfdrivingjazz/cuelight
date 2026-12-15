package renderer

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	playerclient "github.com/selfdrivingjazz/cuelight/internal/player/client"
	qrcode "github.com/skip2/go-qrcode"
)

// One worker owns each session, independent of child windows and item changes.
// Only plain web pages need injected input. Apps poll their own cursor; a
// non-blocking probe beyond the event stream detects control restarts without
// fetching or replaying the app's events.
func watchRemote(ctx context.Context, source RemoteEventSource, remote RemoteDescriptor, input BrowserInputSession, publish func(RemoteDescriptor) error, logf func(string, ...any)) {
	var after int64
	var backoff time.Duration
	renewAt := remoteRenewAt(remote.ExpiresAt)
	pending := false
	for ctx.Err() == nil {
		var err error
		switch {
		case pending:
			err = publish(remote)
			pending = err != nil
		case !renewAt.IsZero() && !time.Now().Before(renewAt):
			creator, ok := source.(RemoteSessionCreator)
			if !ok {
				return
			}
			var session playerclient.RemoteSession
			session, err = creator.CreateRemoteSession(ctx, remote.Generation)
			if err == nil {
				remote = RemoteDescriptor{SessionID: session.ID, Generation: remote.Generation, URL: session.RemoteURL, ShowQR: session.ShowQR, ExpiresAt: session.ExpiresAt}
				renewAt, pending = remoteRenewAt(remote.ExpiresAt), true
			}
		case input == nil:
			if renewAt.IsZero() {
				return
			}
			delay := time.Until(renewAt)
			if remote.ShowQR {
				delay = min(delay, time.Minute)
			}
			if !waitFor(ctx, delay) {
				return
			}
			if time.Now().Before(renewAt) {
				_, err = source.PollRemoteEvents(ctx, remote.SessionID, math.MaxInt64, 0)
			}
		default:
			var page playerclient.RemoteEventPage
			page, err = source.PollRemoteEvents(ctx, remote.SessionID, after, 25*time.Second)
			if err == nil {
				after = max(after, page.NextSequence)
				if len(page.Events) != 0 {
					err = input.SendInput(ctx, page.Events)
				}
			}
		}
		if errors.Is(err, playerclient.ErrRemoteSessionGone) {
			renewAt = time.Now()
			continue
		}
		if err != nil && ctx.Err() == nil {
			logf("remote session: %v\n", err)
			backoff = min(max(2*backoff, time.Second), 30*time.Second)
			if !waitFor(ctx, backoff) {
				return
			}
		} else {
			backoff = 0
		}
	}
}

func remoteRenewAt(expiry time.Time) time.Time {
	if expiry.IsZero() {
		return expiry
	}
	return expiry.Add(-min(3*time.Minute, max(0, time.Until(expiry)/2)))
}

func (c *Chromium) startRemote(state *chromiumState, input BrowserInputSession) {
	if state.remote == nil || c.Remote == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	stop := c.stopWorker
	c.stopWorker = func() {
		cancel()
		if stop != nil {
			stop()
		}
	}
	c.mu.Unlock()
	go watchRemote(ctx, c.Remote, *state.remote, input, func(next RemoteDescriptor) error {
		c.mu.Lock()
		if ctx.Err() != nil {
			c.mu.Unlock()
			return ctx.Err()
		}
		state.remote = &next
		if state.remoteChanged != nil {
			close(state.remoteChanged)
			state.remoteChanged = nil
		}
		overlay, ok := c.session.(BrowserRemoteSession)
		bridge := state.bridge
		c.mu.Unlock()
		if ok && !bridge {
			return overlay.UpdateRemote(ctx, next)
		}
		return nil
	}, c.logf)
}

// The native media page receives only QR pixels, not the session URL. Keep
// them in memory; the bridge's on-disk HTML is shared across rotations.
func (c *Chromium) serveRemoteQR(w http.ResponseWriter, r *http.Request, state *chromiumState) {
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	for {
		c.mu.Lock()
		if state.remoteChanged == nil {
			state.remoteChanged = make(chan struct{})
		}
		remote, changed := state.remote, state.remoteChanged
		c.mu.Unlock()
		var data string
		if remote.ShowQR {
			png, err := qrcode.Encode(remote.URL, qrcode.Medium, -8)
			if err != nil {
				return
			}
			data = base64.StdEncoding.EncodeToString(png)
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil || rc.Flush() != nil {
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}
