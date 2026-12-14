package release

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// PresentationComposition is a fixed logical canvas of independently
	// replaceable layers (zones). Layer defaults are signed in the release;
	// temporary zone placements arrive through the separate placement feed.
	PresentationComposition PresentationKind = "composition"

	// FeatureComposition is required by every composition release and is only
	// advertised by renderers that can stack web, media, and text layers.
	FeatureComposition = "composition"

	CompositionMaxLayers         = 16
	CompositionMaxDimension      = 7680
	CompositionMaxTextRunes      = 2000
	CompositionMaxURLBytes       = 2048
	CompositionMaxNameRunes      = 120
	CompositionMaxIDBytes        = 128
	CompositionMaxZIndex         = 10000
	CompositionMinFontSize       = 8
	CompositionMaxFontSize       = 512
	CompositionMaxPlacementTTL   = 7 * 24 * 60 * 60
	compositionMaxMediaIDBytes   = 256
	compositionLayerIDPatternRaw = `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`
)

// CompositionContentKind names one renderable content form.
type CompositionContentKind string

const (
	CompositionContentText  CompositionContentKind = "text"
	CompositionContentWeb   CompositionContentKind = "web"
	CompositionContentMedia CompositionContentKind = "media"
)

// CompositionContent is the content of a layer default or a temporary zone
// placement. Text is plain text (never HTML); web is an explicit http(s) URL;
// media is authored by MediaID and resolved at publication to the original
// file ArtifactDigest and MediaType. Muted defaults to true when omitted.
type CompositionContent struct {
	Kind           CompositionContentKind `json:"kind"`
	Text           string                 `json:"text,omitempty"`
	URL            string                 `json:"url,omitempty"`
	MediaID        string                 `json:"mediaId,omitempty"`
	ArtifactDigest string                 `json:"artifactDigest,omitempty"`
	MediaType      string                 `json:"mediaType,omitempty"`
	Fit            string                 `json:"fit,omitempty"`
	Color          string                 `json:"color,omitempty"`
	Background     string                 `json:"background,omitempty"`
	FontSize       float64                `json:"fontSize,omitempty"`
	Muted          *bool                  `json:"muted,omitempty"`
}

// IsMuted applies the default: content is muted unless explicitly unmuted.
func (c CompositionContent) IsMuted() bool { return c.Muted == nil || *c.Muted }

// CompositionLayer is one zone of the logical canvas. Coordinates are logical
// pixels relative to the canvas. A layer without Content is transparent.
type CompositionLayer struct {
	ID              string                   `json:"id"`
	Name            string                   `json:"name"`
	X               float64                  `json:"x"`
	Y               float64                  `json:"y"`
	Width           float64                  `json:"width"`
	Height          float64                  `json:"height"`
	ZIndex          int                      `json:"zIndex"`
	Content         *CompositionContent      `json:"content,omitempty"`
	AllowPlacements bool                     `json:"allowPlacements"`
	AllowedKinds    []CompositionContentKind `json:"allowedKinds"`
	MaxTTLSeconds   int                      `json:"maxTtlSeconds"`
}

// CompositionPresentation is the signed composition variant. Payload
// artifacts must be exactly the media artifacts referenced by layer defaults.
type CompositionPresentation struct {
	ID     string             `json:"id"`
	Width  int                `json:"width"`
	Height int                `json:"height"`
	Layers []CompositionLayer `json:"layers"`
}

var (
	compositionLayerIDPattern  = regexp.MustCompile(compositionLayerIDPatternRaw)
	compositionHexColorPattern = regexp.MustCompile(`^(#[0-9A-Fa-f]{3}|#[0-9A-Fa-f]{4}|#[0-9A-Fa-f]{6}|#[0-9A-Fa-f]{8}|transparent)$`)
	compositionRGBColorPattern = regexp.MustCompile(`^rgba?\(\s*(\d{1,3})\s*,\s*(\d{1,3})\s*,\s*(\d{1,3})\s*(?:,\s*(?:0|1|0?\.\d{1,4}|1\.0{1,4})\s*)?\)$`)
)

// CompositionMediaTypes are the original-file media types a media layer may
// reference.
var CompositionMediaTypes = []string{"image/jpeg", "image/png", "image/webp", "video/mp4"}

// ValidCompositionContentKind reports whether kind is a known content kind.
func ValidCompositionContentKind(kind CompositionContentKind) bool {
	return kind == CompositionContentText || kind == CompositionContentWeb || kind == CompositionContentMedia
}

// ValidateCompositionLayerID accepts stable URL-safe zone identifiers.
func ValidateCompositionLayerID(id string) error {
	if !compositionLayerIDPattern.MatchString(id) {
		return errors.New("layer id must be 1-64 letters, digits, '.', '_' or '-' starting with a letter or digit")
	}
	return nil
}

// ValidateCompositionContent validates content. When resolved is true media
// must carry its artifactDigest and mediaType (published releases and
// placement snapshots); otherwise media must name the authored mediaId.
func ValidateCompositionContent(content CompositionContent, resolved bool) error {
	switch content.Kind {
	case CompositionContentText:
		if content.URL != "" || content.MediaID != "" || content.ArtifactDigest != "" || content.MediaType != "" {
			return errors.New("text content must not reference a URL or media")
		}
		if err := validateCompositionText(content.Text); err != nil {
			return err
		}
	case CompositionContentWeb:
		if content.Text != "" || content.MediaID != "" || content.ArtifactDigest != "" || content.MediaType != "" {
			return errors.New("web content must only reference a URL")
		}
		if len(content.URL) > CompositionMaxURLBytes {
			return fmt.Errorf("web url must be at most %d bytes", CompositionMaxURLBytes)
		}
		if err := ValidateWebURL(content.URL); err != nil {
			return err
		}
	case CompositionContentMedia:
		if content.Text != "" || content.URL != "" {
			return errors.New("media content must not contain text or a URL")
		}
		if len(content.MediaID) > compositionMaxMediaIDBytes || strings.ContainsFunc(content.MediaID, unicode.IsControl) {
			return errors.New("media mediaId is invalid")
		}
		if resolved || content.ArtifactDigest != "" || content.MediaType != "" {
			if err := ValidateDigest(content.ArtifactDigest); err != nil {
				return fmt.Errorf("media artifactDigest: %w", err)
			}
			if !slices.Contains(CompositionMediaTypes, content.MediaType) {
				return fmt.Errorf("unsupported composition media type %q", content.MediaType)
			}
		} else if strings.TrimSpace(content.MediaID) == "" {
			return errors.New("media content requires a mediaId")
		}
	default:
		return fmt.Errorf("content kind must be %q, %q, or %q", CompositionContentText, CompositionContentWeb, CompositionContentMedia)
	}
	if content.Fit != "" && content.Fit != "fit" && content.Fit != "fill" {
		return errors.New("content fit must be fit or fill")
	}
	if content.Color != "" && !validCompositionColor(content.Color) {
		return errors.New("content color must be a hex, rgb(), rgba() color or transparent")
	}
	if content.Background != "" && !validCompositionColor(content.Background) {
		return errors.New("content background must be a hex, rgb(), rgba() color or transparent")
	}
	if math.IsNaN(content.FontSize) || math.IsInf(content.FontSize, 0) ||
		(content.FontSize != 0 && (content.FontSize < CompositionMinFontSize || content.FontSize > CompositionMaxFontSize)) {
		return fmt.Errorf("content fontSize must be between %d and %d", CompositionMinFontSize, CompositionMaxFontSize)
	}
	return nil
}

// validCompositionColor accepts only literal colors: #rgb[a], #rrggbb[aa],
// rgb(r,g,b), rgba(r,g,b,a) with 0-255 channels and 0-1 alpha, or
// transparent. Nothing else (url(), var(), expressions) can reach CSS.
func validCompositionColor(value string) bool {
	if compositionHexColorPattern.MatchString(value) {
		return true
	}
	match := compositionRGBColorPattern.FindStringSubmatch(value)
	if match == nil {
		return false
	}
	if strings.HasPrefix(value, "rgba(") != (strings.Count(value, ",") == 3) {
		return false
	}
	for _, channel := range match[1:4] {
		number, err := strconv.Atoi(channel)
		if err != nil || number > 255 {
			return false
		}
	}
	return true
}

func validateCompositionText(text string) error {
	if !utf8.ValidString(text) {
		return errors.New("text must be valid UTF-8")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("text content is required")
	}
	if utf8.RuneCountInString(text) > CompositionMaxTextRunes {
		return fmt.Errorf("text must be at most %d characters", CompositionMaxTextRunes)
	}
	for _, r := range text {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return errors.New("text must not contain control characters")
		}
	}
	return nil
}

// ValidateCompositionLayers validates a canvas and its layers. resolved has
// the ValidateCompositionContent meaning for layer defaults.
func ValidateCompositionLayers(width, height int, layers []CompositionLayer, resolved bool) error {
	if width < 1 || width > CompositionMaxDimension || height < 1 || height > CompositionMaxDimension {
		return fmt.Errorf("composition width and height must be between 1 and %d", CompositionMaxDimension)
	}
	if len(layers) < 1 || len(layers) > CompositionMaxLayers {
		return fmt.Errorf("composition must have between 1 and %d layers", CompositionMaxLayers)
	}
	seen := make(map[string]struct{}, len(layers))
	for _, layer := range layers {
		if err := ValidateCompositionLayerID(layer.ID); err != nil {
			return err
		}
		if _, exists := seen[layer.ID]; exists {
			return fmt.Errorf("layer %q is listed more than once", layer.ID)
		}
		seen[layer.ID] = struct{}{}
		if err := validateCompositionName(layer.Name); err != nil {
			return fmt.Errorf("layer %q name: %w", layer.ID, err)
		}
		for _, value := range []float64{layer.X, layer.Y, layer.Width, layer.Height} {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return fmt.Errorf("layer %q geometry must be finite", layer.ID)
			}
		}
		if layer.X < 0 || layer.Y < 0 || layer.Width <= 0 || layer.Height <= 0 ||
			layer.X+layer.Width > float64(width) || layer.Y+layer.Height > float64(height) {
			return fmt.Errorf("layer %q must lie inside the canvas with a positive size", layer.ID)
		}
		if layer.ZIndex < -CompositionMaxZIndex || layer.ZIndex > CompositionMaxZIndex {
			return fmt.Errorf("layer %q zIndex must be between %d and %d", layer.ID, -CompositionMaxZIndex, CompositionMaxZIndex)
		}
		if layer.Content != nil {
			if err := ValidateCompositionContent(*layer.Content, resolved); err != nil {
				return fmt.Errorf("layer %q: %w", layer.ID, err)
			}
		}
		kinds := make(map[CompositionContentKind]struct{}, len(layer.AllowedKinds))
		for _, kind := range layer.AllowedKinds {
			if !ValidCompositionContentKind(kind) {
				return fmt.Errorf("layer %q allows unknown content kind %q", layer.ID, kind)
			}
			if _, exists := kinds[kind]; exists {
				return fmt.Errorf("layer %q lists content kind %q more than once", layer.ID, kind)
			}
			kinds[kind] = struct{}{}
		}
		if layer.MaxTTLSeconds < 0 || layer.MaxTTLSeconds > CompositionMaxPlacementTTL {
			return fmt.Errorf("layer %q maxTtlSeconds must be between 0 and %d", layer.ID, CompositionMaxPlacementTTL)
		}
		if layer.AllowPlacements && (len(layer.AllowedKinds) == 0 || layer.MaxTTLSeconds < 1) {
			return fmt.Errorf("layer %q allows placements but has no allowed kinds or positive maxTtlSeconds", layer.ID)
		}
	}
	return nil
}

func validateCompositionName(name string) error {
	if !utf8.ValidString(name) || strings.TrimSpace(name) == "" {
		return errors.New("name is required")
	}
	if utf8.RuneCountInString(name) > CompositionMaxNameRunes {
		return fmt.Errorf("name must be at most %d characters", CompositionMaxNameRunes)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return errors.New("name must not contain control characters")
	}
	return nil
}

// ValidateCompositionPresentation validates the signed (resolved) form.
func ValidateCompositionPresentation(composition CompositionPresentation) error {
	if strings.TrimSpace(composition.ID) == "" || len(composition.ID) > CompositionMaxIDBytes || strings.ContainsFunc(composition.ID, unicode.IsControl) {
		return errors.New("composition id is required")
	}
	return ValidateCompositionLayers(composition.Width, composition.Height, composition.Layers, true)
}

// ValidateCompositionPlacement checks that content may be placed into layer
// for ttlSeconds. Content must already be valid for the zone's kinds.
func ValidateCompositionPlacement(layer CompositionLayer, content CompositionContent, ttlSeconds int) error {
	if !layer.AllowPlacements {
		return fmt.Errorf("zone %q does not accept placements", layer.ID)
	}
	if !slices.Contains(layer.AllowedKinds, content.Kind) {
		return fmt.Errorf("zone %q does not accept %q content", layer.ID, content.Kind)
	}
	if ttlSeconds < 1 || ttlSeconds > layer.MaxTTLSeconds {
		return fmt.Errorf("ttlSeconds must be between 1 and %d for zone %q", layer.MaxTTLSeconds, layer.ID)
	}
	return nil
}

// Layer returns the layer with id.
func (c CompositionPresentation) Layer(id string) (CompositionLayer, bool) {
	for _, layer := range c.Layers {
		if layer.ID == id {
			return layer, true
		}
	}
	return CompositionLayer{}, false
}

// ArtifactDigests returns the sorted unique media artifacts referenced by
// layer defaults: the composition's artifact closure.
func (c CompositionPresentation) ArtifactDigests() []string {
	digests := make([]string, 0, len(c.Layers))
	for _, layer := range c.Layers {
		if layer.Content != nil && layer.Content.Kind == CompositionContentMedia && layer.Content.ArtifactDigest != "" {
			digests = append(digests, layer.Content.ArtifactDigest)
		}
	}
	return sortedUnique(digests)
}

// CompositionPlayback returns the composition when this is a composition
// release.
func (p PayloadV1) CompositionPlayback() (CompositionPresentation, bool) {
	p = normalized(p)
	if p.Presentation.Kind != PresentationComposition || p.Presentation.Composition == nil {
		return CompositionPresentation{}, false
	}
	return *p.Presentation.Composition, true
}

func normalizedComposition(composition CompositionPresentation) CompositionPresentation {
	layers := make([]CompositionLayer, len(composition.Layers))
	for index, layer := range composition.Layers {
		kinds := slices.Clone(layer.AllowedKinds)
		slices.Sort(kinds)
		kinds = slices.Compact(kinds)
		if kinds == nil {
			kinds = []CompositionContentKind{}
		}
		layer.AllowedKinds = kinds
		if layer.Content != nil {
			content := *layer.Content
			if content.Muted != nil {
				muted := *content.Muted
				content.Muted = &muted
			}
			layer.Content = &content
		}
		layers[index] = layer
	}
	composition.Layers = layers
	return composition
}

func validateCompositionRelease(payload PayloadV1, composition CompositionPresentation) error {
	if payload.SchemaVersion != SchemaVersion {
		return fmt.Errorf("composition releases require schemaVersion %q", SchemaVersion)
	}
	if !slices.Contains(payload.RequiredFeatures, FeatureComposition) {
		return fmt.Errorf("composition releases must require the %q feature", FeatureComposition)
	}
	if err := ValidateCompositionPresentation(composition); err != nil {
		return err
	}
	closure := composition.ArtifactDigests()
	if len(closure) != len(payload.Artifacts) {
		return errors.New("composition artifacts must be exactly the media referenced by layers")
	}
	artifactTypes := make(map[string]string, len(payload.Artifacts))
	for _, artifact := range payload.Artifacts {
		artifactTypes[artifact.Digest] = artifact.MediaType
	}
	for _, digest := range closure {
		if _, ok := artifactTypes[digest]; !ok {
			return errors.New("composition artifacts must be exactly the media referenced by layers")
		}
	}
	for _, layer := range composition.Layers {
		if layer.Content != nil && layer.Content.Kind == CompositionContentMedia && artifactTypes[layer.Content.ArtifactDigest] != layer.Content.MediaType {
			return fmt.Errorf("layer %q media type does not match artifact", layer.ID)
		}
	}
	return nil
}
