package renderer

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// ScreenRenderer describes concerns outside signed playback state. Changing
// preferences does not create a new playback generation or reload the media.
type ScreenRenderer interface {
	SetScreenPreferences(context.Context, protocol.ScreenPreferences)
	Display(context.Context) *protocol.DisplayMetrics
}

func (c *Composite) SetScreenPreferences(ctx context.Context, prefs protocol.ScreenPreferences) {
	if target, ok := c.Media.(ScreenRenderer); ok {
		target.SetScreenPreferences(ctx, prefs)
	}
	if c.Web != c.Media {
		if target, ok := c.Web.(ScreenRenderer); ok {
			target.SetScreenPreferences(ctx, prefs)
		}
	}
}

func (c *Composite) Display(ctx context.Context) *protocol.DisplayMetrics {
	if target, ok := c.Web.(ScreenRenderer); ok {
		if display := target.Display(ctx); display != nil {
			return display
		}
	}
	if c.Media != c.Web {
		if target, ok := c.Media.(ScreenRenderer); ok {
			return target.Display(ctx)
		}
	}
	return nil
}

func (c *Chromium) SetScreenPreferences(ctx context.Context, prefs protocol.ScreenPreferences) {
	c.mu.Lock()
	if prefs == c.preferences {
		c.mu.Unlock()
		return
	}
	c.preferences = prefs
	if c.preferencesChanged != nil {
		close(c.preferencesChanged)
		c.preferencesChanged = nil
	}
	c.mu.Unlock()
	if desktop, ok := c.launcher.(*HTTPBrowserLauncher); ok {
		if err := desktop.expect(ctx, "/v1/screen-preferences", prefs, "screen preferences"); err != nil {
			c.logf("desktop screen preferences: %v\n", err)
		}
	}
}

func (c *Chromium) Display(ctx context.Context) *protocol.DisplayMetrics {
	if desktop, ok := c.launcher.(*HTTPBrowserLauncher); ok {
		response, err := desktop.request(ctx, http.MethodGet, "/v1/display", nil)
		if err != nil {
			return nil
		}
		defer response.Body.Close()
		var display protocol.DisplayMetrics
		if response.StatusCode == http.StatusOK && json.NewDecoder(response.Body).Decode(&display) == nil && display.Valid() {
			return &display
		}
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.display
}

func (c *Chromium) serveDisplay(w http.ResponseWriter, r *http.Request) {
	var display protocol.DisplayMetrics
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&display); err != nil || !display.Valid() || display.DeviceClass != "native" {
		http.Error(w, "invalid display metrics", http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.display = &display
	c.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (c *Chromium) serveScreenPreferences(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	for {
		c.mu.Lock()
		if c.preferencesChanged == nil {
			c.preferencesChanged = make(chan struct{})
		}
		prefs, changed := c.preferences, c.preferencesChanged
		c.mu.Unlock()
		if _, err := fmt.Fprintf(w, "data: %t\n\n", prefs.GalleryMode); err != nil || rc.Flush() != nil {
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

// mpv removes overlays when their IPC client disconnects, so the overlay
// owns a separate connection for as long as its attribution is visible.
type mpvOverlay struct {
	connection net.Conn
	decoder    *json.Decoder
	data       string
}

type mpvGallery struct {
	mpvOverlay
	enabled bool
}

var assText = strings.NewReplacer("\\", "\\\uFEFF", "{", "\\{", "}", "\\}", "\r", " ", "\n", " ")

func galleryASS(display *release.DisplayMetadata) string {
	if display == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	for _, value := range []string{display.Artist, display.Credit, display.Source} {
		if value != "" {
			parts = append(parts, assText.Replace(value))
		}
	}
	if display.Title == "" && len(parts) == 0 {
		return ""
	}
	text := `{\an7\pos(28,28)\bord4\shad1\b1\fs32}` + assText.Replace(display.Title)
	if len(parts) != 0 {
		if display.Title != "" {
			text += `\N`
		}
		text += `{\b0\fs22}` + strings.Join(parts, " · ")
	}
	return text
}

func (m *MPV) SetScreenPreferences(ctx context.Context, prefs protocol.ScreenPreferences) {
	m.galleryMu.Lock()
	defer m.galleryMu.Unlock()
	if m.gallery.enabled == prefs.GalleryMode {
		return
	}
	m.gallery.enabled = prefs.GalleryMode
	if current := m.current.Load(); current != nil {
		display := current.Display
		if current.Kind == release.PresentationMediaSchedule {
			item, _ := SelectScheduleItem(current.Schedule, m.now())
			display = item.Display
		}
		m.updateGalleryLocked(ctx, display)
	}
}

func (m *MPV) updateGallery(ctx context.Context, display *release.DisplayMetadata) {
	m.galleryMu.Lock()
	defer m.galleryMu.Unlock()
	m.updateGalleryLocked(ctx, display)
}

func (m *MPV) updateGalleryLocked(ctx context.Context, display *release.DisplayMetadata) {
	state := &m.gallery
	data := ""
	if state.enabled {
		data = galleryASS(display)
	}
	m.setOverlay(ctx, &state.mpvOverlay, data, 1280, 720, 10)
}

func (m *MPV) setOverlay(ctx context.Context, state *mpvOverlay, data string, width, height, z int) {
	if data == state.data {
		return
	}
	closeOverlay := func() {
		if state.connection != nil {
			_ = state.connection.Close()
		}
		state.connection, state.decoder, state.data = nil, nil, ""
	}
	if data == "" {
		closeOverlay()
		return
	}
	deadline := time.Now().Add(time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	if state.connection == nil {
		conn, err := (&net.Dialer{Deadline: deadline}).DialContext(ctx, "unix", m.SocketPath)
		if err != nil {
			return
		}
		state.connection, state.decoder = conn, json.NewDecoder(conn)
	}
	_ = state.connection.SetDeadline(deadline)
	id := m.requestID.Add(1)
	if err := json.NewEncoder(state.connection).Encode(map[string]any{
		"command": []any{"osd-overlay", 1, "ass-events", data, width, height, z}, "request_id": id,
	}); err != nil {
		closeOverlay()
		return
	}
	for {
		var response mpvResponse
		if err := state.decoder.Decode(&response); err != nil {
			closeOverlay()
			return
		}
		if response.RequestID == id {
			if response.Error == "success" {
				state.data = data
			} else {
				closeOverlay()
			}
			return
		}
	}
}

func (m *MPV) Display(ctx context.Context) *protocol.DisplayMetrics {
	response, err := m.command(ctx, []any{"get_property", "osd-dimensions"})
	var dimensions struct{ W, H int }
	if err != nil || json.Unmarshal(response.Data, &dimensions) != nil || dimensions.W <= 0 || dimensions.H <= 0 {
		return nil
	}
	scale := 1.0
	if response, err := m.command(ctx, []any{"get_property", "display-hidpi-scale"}); err == nil {
		var ratio float64
		if json.Unmarshal(response.Data, &ratio) == nil && ratio > 0 && ratio <= 20 {
			scale = ratio
		}
	}
	return &protocol.DisplayMetrics{
		ViewportWidth: int(math.Round(float64(dimensions.W) / scale)), ViewportHeight: int(math.Round(float64(dimensions.H) / scale)),
		OutputWidth: dimensions.W, OutputHeight: dimensions.H, DevicePixelRatio: scale, DeviceClass: "native",
	}
}
