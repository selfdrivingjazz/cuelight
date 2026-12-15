package renderer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// CompositionContentSpec is layer content as sent to the desktop renderer.
// Media is referenced only by a loopback bridge URL; the renderer never sees
// cache paths or control-plane credentials.
type CompositionContentSpec struct {
	Kind       release.CompositionContentKind `json:"kind"`
	Text       string                         `json:"text,omitempty"`
	URL        string                         `json:"url,omitempty"`
	MediaURL   string                         `json:"mediaUrl,omitempty"`
	MediaType  string                         `json:"mediaType,omitempty"`
	Fit        string                         `json:"fit"`
	Color      string                         `json:"color,omitempty"`
	Background string                         `json:"background,omitempty"`
	FontSize   float64                        `json:"fontSize,omitempty"`
	Muted      bool                           `json:"muted"`
}

// CompositionLayerSpec is one zone of the logical canvas.
type CompositionLayerSpec struct {
	ID      string                  `json:"id"`
	X       float64                 `json:"x"`
	Y       float64                 `json:"y"`
	Width   float64                 `json:"width"`
	Height  float64                 `json:"height"`
	ZIndex  int                     `json:"zIndex"`
	Content *CompositionContentSpec `json:"content,omitempty"`
}

// CompositionLaunch creates a composition output in the desktop renderer.
type CompositionLaunch struct {
	ID     string                 `json:"id"`
	Width  int                    `json:"width"`
	Height int                    `json:"height"`
	Layers []CompositionLayerSpec `json:"layers"`
}

// CompositionPlacementSpec overrides one zone until ExpiresAt (local clock).
type CompositionPlacementSpec struct {
	ID        string                 `json:"id"`
	ZoneID    string                 `json:"zoneId"`
	Content   CompositionContentSpec `json:"content"`
	ExpiresAt time.Time              `json:"expiresAt"`
}

// CompositionBrowserLauncher is implemented only by the desktop renderer,
// which stacks persistent native views per layer.
type CompositionBrowserLauncher interface {
	LaunchComposition(context.Context, CompositionLaunch) (BrowserSession, error)
}

// BrowserPlacementSession replaces the complete placement set of a
// composition output without reloading layer defaults.
type BrowserPlacementSession interface {
	SetPlacements(context.Context, []CompositionPlacementSpec) error
}

// ErrPlacementTarget reports placements for a composition that is not the
// renderer's active output.
var ErrPlacementTarget = errors.New("placements do not target the active composition")

func (l *HTTPBrowserLauncher) LaunchComposition(ctx context.Context, launch CompositionLaunch) (BrowserSession, error) {
	return l.createWindow(ctx, struct {
		Kind        string            `json:"kind"`
		Composition CompositionLaunch `json:"composition"`
	}{Kind: "composition", Composition: launch})
}

func (s *httpBrowserSession) SetPlacements(ctx context.Context, placements []CompositionPlacementSpec) error {
	if placements == nil {
		placements = []CompositionPlacementSpec{}
	}
	response, err := s.launcher.request(ctx, http.MethodPost, path.Join("/v1/windows", url.PathEscape(s.id), "placements"), map[string]any{"placements": placements})
	if err != nil {
		return err
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("desktop renderer placement update returned HTTP %d", response.StatusCode)
	}
	return nil
}

func bridgeMediaURL(base, digest string) string {
	return base + "/bridge/v1/media/" + digest
}

func compositionContentSpec(content release.CompositionContent, base string) CompositionContentSpec {
	spec := CompositionContentSpec{
		Kind: content.Kind, Text: content.Text, URL: content.URL, Fit: content.Fit,
		Color: content.Color, Background: content.Background, FontSize: content.FontSize, Muted: content.IsMuted(),
	}
	if spec.Fit == "" {
		spec.Fit = "fit"
	}
	if content.Kind == release.CompositionContentMedia {
		spec.MediaURL, spec.MediaType = bridgeMediaURL(base, content.ArtifactDigest), content.MediaType
	}
	return spec
}

func compositionLaunch(composition release.CompositionPresentation, base string) CompositionLaunch {
	launch := CompositionLaunch{ID: composition.ID, Width: composition.Width, Height: composition.Height, Layers: make([]CompositionLayerSpec, 0, len(composition.Layers))}
	for _, layer := range composition.Layers {
		spec := CompositionLayerSpec{ID: layer.ID, X: layer.X, Y: layer.Y, Width: layer.Width, Height: layer.Height, ZIndex: layer.ZIndex}
		if layer.Content != nil {
			content := compositionContentSpec(*layer.Content, base)
			spec.Content = &content
		}
		launch.Layers = append(launch.Layers, spec)
	}
	return launch
}

// prepareComposition checks the verified composition and its cached default
// media; the bridge serves media by digest once started.
func (c *Chromium) prepareComposition(candidate Candidate) error {
	if candidate.ReleaseDigest == "" || candidate.Composition == nil {
		return errors.New("composition candidate is incomplete")
	}
	if _, ok := c.launcher.(CompositionBrowserLauncher); !ok {
		return errors.New("composition presentations require the desktop renderer")
	}
	if err := release.ValidateCompositionPresentation(*candidate.Composition); err != nil {
		return err
	}
	media := make(map[string]string)
	for _, digest := range candidate.Composition.ArtifactDigests() {
		source := candidate.CompositionMedia[digest]
		if info, err := os.Stat(source); source == "" || err != nil || info.IsDir() {
			return fmt.Errorf("composition media %s is not cached", digest)
		}
		media[digest] = source
	}
	c.mu.Lock()
	removeChromiumState(c.pending)
	c.pending = &chromiumState{candidate: candidate, media: media, defaultMedia: maps.Clone(media)}
	c.mu.Unlock()
	return nil
}

// startComposition opens the composition output once the bridge serves its
// media. Readiness is a live output with every layer created.
func (c *Chromium) startComposition(ctx context.Context, state *chromiumState, base string) error {
	launcher, ok := c.launcher.(CompositionBrowserLauncher)
	if !ok {
		_ = c.abortPending(context.Background())
		return errors.New("composition presentations require the desktop renderer")
	}
	session, err := launcher.LaunchComposition(ctx, compositionLaunch(*state.candidate.Composition, base))
	if err != nil {
		_ = c.abortPending(context.Background())
		return err
	}
	alive, err := session.Alive(ctx)
	if err == nil && !alive {
		err = errors.New("composition output exited during startup")
	}
	if remote := state.remote; err == nil && remote != nil && remote.ShowQR {
		if overlay, ok := session.(BrowserRemoteSession); ok {
			err = overlay.UpdateRemote(ctx, *remote)
		}
	}
	if err != nil {
		_ = session.Stop(context.Background())
		_ = c.abortPending(context.Background())
		return err
	}
	c.mu.Lock()
	c.session = session
	state.session, state.base, state.ready = session, base, true
	c.mu.Unlock()
	c.startRemote(state, nil)
	return nil
}

// ApplyPlacements shows the complete placement set over the active
// composition. Layer defaults stay loaded; only overridden zones change.
func (c *Chromium) ApplyPlacements(ctx context.Context, releaseDigest string, placements []Placement) error {
	c.mu.Lock()
	state := c.current
	if c.pending != nil && c.pending.candidate.ReleaseDigest == releaseDigest {
		state = c.pending
	}
	if state == nil || state.candidate.ReleaseDigest != releaseDigest || state.candidate.Composition == nil || state.session == nil || state.session != c.session {
		c.mu.Unlock()
		return ErrPlacementTarget
	}
	session, ok := state.session.(BrowserPlacementSession)
	if !ok {
		c.mu.Unlock()
		return errors.New("desktop renderer does not support placements")
	}
	composition := *state.candidate.Composition
	specs := make([]CompositionPlacementSpec, 0, len(placements))
	zones := make(map[string]struct{}, len(placements))
	keep := maps.Clone(state.defaultMedia)
	for _, placement := range placements {
		layer, exists := composition.Layer(placement.ZoneID)
		if !exists || !layer.AllowPlacements || !slices.Contains(layer.AllowedKinds, placement.Content.Kind) {
			c.mu.Unlock()
			return fmt.Errorf("placement %q does not fit zone %q", placement.ID, placement.ZoneID)
		}
		if _, duplicate := zones[placement.ZoneID]; duplicate {
			c.mu.Unlock()
			return fmt.Errorf("zone %q has more than one placement", placement.ZoneID)
		}
		zones[placement.ZoneID] = struct{}{}
		if err := release.ValidateCompositionContent(placement.Content, true); err != nil {
			c.mu.Unlock()
			return fmt.Errorf("placement %q: %w", placement.ID, err)
		}
		if placement.Content.Kind == release.CompositionContentMedia {
			if info, err := os.Stat(placement.Source); placement.Source == "" || err != nil || info.IsDir() {
				c.mu.Unlock()
				return fmt.Errorf("placement %q media is not cached", placement.ID)
			}
			keep[placement.Content.ArtifactDigest] = placement.Source
			state.media[placement.Content.ArtifactDigest] = placement.Source
		}
		specs = append(specs, CompositionPlacementSpec{
			// Millisecond precision: the renderer's clock and timers are ms-based.
			ID: placement.ID, ZoneID: placement.ZoneID, ExpiresAt: placement.ExpiresAt.UTC().Truncate(time.Millisecond),
			Content: compositionContentSpec(placement.Content, state.base),
		})
	}
	c.mu.Unlock()
	if err := session.SetPlacements(ctx, specs); err != nil {
		return err
	}
	// Media of replaced placements stays served until the renderer has
	// switched away from it.
	c.mu.Lock()
	if state.session == c.session {
		state.media = keep
	}
	c.mu.Unlock()
	return nil
}

var _ PlacementRenderer = (*Chromium)(nil)
