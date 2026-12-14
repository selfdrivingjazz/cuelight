// Package compositions defines the library's reusable screen compositions: a
// logical canvas of named layers (zones), each with optional default content
// and an operator-owned placement policy. Assigning a composition to a screen
// publishes a signed composition release with media resolved to original
// file artifacts.
package compositions

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/selfdrivingjazz/cuelight/internal/control/page"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

const (
	MaxNameRunes        = 200
	MaxDescriptionRunes = 2000
	// ArtifactReady is the only artifact state a composition may show.
	ArtifactReady = "ready"
)

var (
	ErrNotFound            = errors.New("composition not found")
	ErrInvalid             = errors.New("invalid composition")
	ErrNameConflict        = errors.New("a composition with this name exists")
	ErrVersionConflict     = errors.New("composition version does not match")
	ErrInUse               = errors.New("composition is assigned to a screen or used by a profile")
	ErrIdempotencyConflict = errors.New("idempotency key was already used with a different request")
	// ErrMediaUnavailable reports a media layer whose media item is unknown,
	// not a file, not ready, or of a type compositions cannot show.
	ErrMediaUnavailable = errors.New("composition media is unavailable")
)

// ETag is the entity tag compositions are served with; If-Match uses it.
func ETag(version int64) string { return fmt.Sprintf("\"v%d\"", version) }

type Mutation struct {
	ActorID         string
	IdempotencyKey  string
	ExpectedVersion int64
	Now             time.Time
}

// Input is a composition definition in authored form: media layers name a
// media item by MediaID; artifact fields are resolved at publication.
type Input struct {
	Name        string                       `json:"name"`
	Description string                       `json:"description,omitempty"`
	Width       int                          `json:"width"`
	Height      int                          `json:"height"`
	Layers      []canonical.CompositionLayer `json:"layers"`
}

type Composition struct {
	ID          string                       `json:"id"`
	Name        string                       `json:"name"`
	Description string                       `json:"description"`
	Width       int                          `json:"width"`
	Height      int                          `json:"height"`
	Layers      []canonical.CompositionLayer `json:"layers"`
	Version     int64                        `json:"version"`
	CreatedBy   string                       `json:"createdBy"`
	UpdatedBy   string                       `json:"updatedBy"`
	CreatedAt   time.Time                    `json:"createdAt"`
	UpdatedAt   time.Time                    `json:"updatedAt"`
}

type Page struct {
	Items      []Composition
	NextCursor string
	HasMore    bool
}

// MediaArtifact is a media item's original file artifact.
type MediaArtifact struct {
	Digest    string
	Size      int64
	MediaType string
	State     string
}

// MediaResolver resolves a file media item to its original artifact and
// reports ErrMediaUnavailable for anything a composition cannot show.
type MediaResolver func(mediaID string) (MediaArtifact, error)

// Repository persists compositions. Get/Update/Delete report ErrNotFound for
// unknown IDs; Create/Update report ErrNameConflict for duplicate names;
// Update/Delete report ErrVersionConflict for a stale expected version (zero
// means any version for Delete); Delete reports ErrInUse while referenced.
type Repository interface {
	CreateComposition(context.Context, Mutation, Input) (Composition, error)
	Composition(context.Context, string) (Composition, error)
	ListCompositions(ctx context.Context, cursor string, limit int) (Page, error)
	UpdateComposition(ctx context.Context, mutation Mutation, id string, input Input) (Composition, error)
	DeleteComposition(ctx context.Context, mutation Mutation, id string) error
}

// Normalize trims text, canonicalizes layer policy fields, drops any
// client-supplied resolved media fields, and validates the authored form.
// Every media layer is resolved through resolve so unknown or unsupported
// media is rejected when the definition is saved.
func Normalize(input Input, resolve MediaResolver) (Input, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.Description = strings.TrimSpace(input.Description)
	if input.Name == "" || !utf8.ValidString(input.Name) || utf8.RuneCountInString(input.Name) > MaxNameRunes || strings.ContainsFunc(input.Name, unicode.IsControl) {
		return Input{}, fmt.Errorf("%w: name must be 1-%d characters without control characters", ErrInvalid, MaxNameRunes)
	}
	if !utf8.ValidString(input.Description) || utf8.RuneCountInString(input.Description) > MaxDescriptionRunes {
		return Input{}, fmt.Errorf("%w: description must be at most %d characters", ErrInvalid, MaxDescriptionRunes)
	}
	layers := make([]canonical.CompositionLayer, len(input.Layers))
	for index, layer := range input.Layers {
		layer.AllowedKinds = slices.Clone(layer.AllowedKinds)
		slices.Sort(layer.AllowedKinds)
		if layer.AllowedKinds == nil {
			layer.AllowedKinds = []canonical.CompositionContentKind{}
		}
		if layer.Content != nil {
			content := *layer.Content
			content.MediaID = strings.TrimSpace(content.MediaID)
			content.ArtifactDigest, content.MediaType = "", ""
			if content.Kind != canonical.CompositionContentMedia {
				content.MediaID = ""
			}
			if content.Muted != nil {
				muted := *content.Muted
				content.Muted = &muted
			}
			layer.Content = &content
		}
		layers[index] = layer
	}
	input.Layers = layers
	if err := canonical.ValidateCompositionLayers(input.Width, input.Height, input.Layers, false); err != nil {
		return Input{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if _, _, err := Resolve("validation", input.Width, input.Height, input.Layers, resolve); err != nil {
		return Input{}, err
	}
	return input, nil
}

// ResolveContent returns content in published form: media content gains its
// original artifact digest and media type. The resolved content is validated.
func ResolveContent(content canonical.CompositionContent, resolve MediaResolver) (canonical.CompositionContent, *MediaArtifact, error) {
	var artifact *MediaArtifact
	if content.Kind == canonical.CompositionContentMedia {
		if content.MediaID == "" {
			return canonical.CompositionContent{}, nil, fmt.Errorf("%w: media content needs mediaId", ErrInvalid)
		}
		if resolve == nil {
			return canonical.CompositionContent{}, nil, fmt.Errorf("%w: media resolver is not configured", ErrMediaUnavailable)
		}
		resolved, err := resolve(content.MediaID)
		if err != nil {
			return canonical.CompositionContent{}, nil, err
		}
		if !slices.Contains(canonical.CompositionMediaTypes, resolved.MediaType) {
			return canonical.CompositionContent{}, nil, fmt.Errorf("%w: media %s has unsupported type %q", ErrMediaUnavailable, content.MediaID, resolved.MediaType)
		}
		if resolved.State != ArtifactReady {
			return canonical.CompositionContent{}, nil, fmt.Errorf("%w: media %s is not ready", ErrMediaUnavailable, content.MediaID)
		}
		content.ArtifactDigest, content.MediaType = resolved.Digest, resolved.MediaType
		artifact = &resolved
	} else {
		content.MediaID, content.ArtifactDigest, content.MediaType = "", "", ""
	}
	if err := canonical.ValidateCompositionContent(content, true); err != nil {
		return canonical.CompositionContent{}, nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return content, artifact, nil
}

// Resolve builds the published presentation for a composition and the
// unique media artifacts its layer defaults reference, sorted by digest.
func Resolve(id string, width, height int, layers []canonical.CompositionLayer, resolve MediaResolver) (canonical.CompositionPresentation, []MediaArtifact, error) {
	presentation := canonical.CompositionPresentation{ID: id, Width: width, Height: height, Layers: make([]canonical.CompositionLayer, len(layers))}
	artifacts := map[string]MediaArtifact{}
	for index, layer := range layers {
		layer.AllowedKinds = slices.Clone(layer.AllowedKinds)
		if layer.AllowedKinds == nil {
			layer.AllowedKinds = []canonical.CompositionContentKind{}
		}
		if layer.Content != nil {
			content, artifact, err := ResolveContent(*layer.Content, resolve)
			if err != nil {
				return canonical.CompositionPresentation{}, nil, fmt.Errorf("layer %q: %w", layer.ID, err)
			}
			layer.Content = &content
			if artifact != nil {
				artifacts[artifact.Digest] = *artifact
			}
		}
		presentation.Layers[index] = layer
	}
	if err := canonical.ValidateCompositionPresentation(presentation); err != nil {
		return canonical.CompositionPresentation{}, nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	result := make([]MediaArtifact, 0, len(artifacts))
	for _, artifact := range artifacts {
		result = append(result, artifact)
	}
	slices.SortFunc(result, func(a, b MediaArtifact) int { return strings.Compare(a.Digest, b.Digest) })
	return presentation, result, nil
}

// List reads one keyset page of compositions for an HTTP query. Only cursor
// and limit are supported.
func List(ctx context.Context, repository Repository, values url.Values) (page.Response[Composition], error) {
	request, err := page.Parse(values)
	if err != nil {
		return page.Response[Composition]{}, err
	}
	if request.Search != "" || request.Sort != "" || request.Order != "asc" || len(request.Filters) != 0 {
		return page.Response[Composition]{}, fmt.Errorf("%w: compositions support only cursor and limit", ErrInvalid)
	}
	result, err := repository.ListCompositions(ctx, request.Cursor, request.Limit)
	if err != nil {
		return page.Response[Composition]{}, err
	}
	var next *string
	if result.NextCursor != "" {
		next = &result.NextCursor
	}
	return page.NewResponse(result.Items, next, nil, result.HasMore), nil
}
