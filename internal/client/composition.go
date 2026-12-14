package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// CompositionInput describes a reusable logical canvas and its named layers.
type CompositionInput struct {
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	Width       int                        `json:"width"`
	Height      int                        `json:"height"`
	Layers      []release.CompositionLayer `json:"layers"`
}

// PlacementInput temporarily replaces one zone's visible content.
type PlacementInput struct {
	Content    release.CompositionContent `json:"content"`
	TTLSeconds int                        `json:"ttlSeconds"`
}

// PlacementTokenInput limits an agent to specific zones on one screen.
type PlacementTokenInput struct {
	Name             string   `json:"name"`
	ZoneIDs          []string `json:"zoneIds"`
	AllowedKinds     []string `json:"allowedKinds"`
	MaxTTLSeconds    int      `json:"maxTtlSeconds"`
	ExpiresInSeconds int      `json:"expiresInSeconds"`
}

type PlacementToken struct {
	ID            string   `json:"id"`
	Token         string   `json:"token"`
	ExpiresAt     string   `json:"expiresAt"`
	NodeID        string   `json:"nodeId"`
	ZoneIDs       []string `json:"zoneIds"`
	AllowedKinds  []string `json:"allowedKinds"`
	MaxTTLSeconds int      `json:"maxTtlSeconds"`
}

func (c *Client) ListCompositionsPage(ctx context.Context, request PageRequest) (Page[Document], error) {
	return c.documentPage(ctx, "/compositions", request)
}

func (c *Client) GetComposition(ctx context.Context, id string) (Document, error) {
	var result Document
	err := c.doJSON(ctx, http.MethodGet, "/compositions/"+url.PathEscape(id), nil, "", "", &result, http.StatusOK)
	return result, err
}

func (c *Client) CreateComposition(ctx context.Context, input CompositionInput, key string) (Document, error) {
	var result Document
	err := c.doJSON(ctx, http.MethodPost, "/compositions", input, key, "", &result, http.StatusCreated)
	return result, err
}

func (c *Client) UpdateComposition(ctx context.Context, id, ifMatch, key string, input CompositionInput) (Document, error) {
	var result Document
	err := c.doJSON(ctx, http.MethodPatch, "/compositions/"+url.PathEscape(id), input, key, ifMatch, &result, http.StatusOK)
	return result, err
}

func (c *Client) DeleteComposition(ctx context.Context, id, ifMatch, key string) error {
	return c.doJSON(ctx, http.MethodDelete, "/compositions/"+url.PathEscape(id), nil, key, ifMatch, nil, http.StatusNoContent)
}

func (c *Client) GetPlacements(ctx context.Context, nodeID string) (protocol.PlacementSnapshot, error) {
	var result protocol.PlacementSnapshot
	err := c.doJSON(ctx, http.MethodGet, "/nodes/"+url.PathEscape(nodeID)+"/placements", nil, "", "", &result, http.StatusOK)
	return result, err
}

func (c *Client) PostPlacement(ctx context.Context, nodeID, zoneID, key string, input PlacementInput) (protocol.Placement, error) {
	var result protocol.Placement
	path := "/nodes/" + url.PathEscape(nodeID) + "/zones/" + url.PathEscape(zoneID) + "/placements"
	err := c.doJSON(ctx, http.MethodPost, path, input, key, "", &result, http.StatusCreated)
	return result, err
}

func (c *Client) DeletePlacement(ctx context.Context, nodeID, placementID, key string) error {
	path := "/nodes/" + url.PathEscape(nodeID) + "/placements/" + url.PathEscape(placementID)
	return c.doJSON(ctx, http.MethodDelete, path, nil, key, "", nil, http.StatusNoContent)
}

func (c *Client) ClearPlacements(ctx context.Context, nodeID, key string) error {
	return c.doJSON(ctx, http.MethodDelete, "/nodes/"+url.PathEscape(nodeID)+"/placements", nil, key, "", nil, http.StatusNoContent)
}

func (c *Client) CreatePlacementToken(ctx context.Context, nodeID, key string, input PlacementTokenInput) (PlacementToken, error) {
	var result PlacementToken
	err := c.doJSON(ctx, http.MethodPost, "/nodes/"+url.PathEscape(nodeID)+"/placement-tokens", input, key, "", &result, http.StatusCreated)
	return result, err
}

func (c *Client) ListPlacementTokens(ctx context.Context, nodeID string) ([]Document, error) {
	var result struct {
		Items []Document `json:"items"`
	}
	err := c.doJSON(ctx, http.MethodGet, "/nodes/"+url.PathEscape(nodeID)+"/placement-tokens", nil, "", "", &result, http.StatusOK)
	return result.Items, err
}

func (c *Client) RevokePlacementToken(ctx context.Context, nodeID, tokenID, key string) error {
	path := "/nodes/" + url.PathEscape(nodeID) + "/placement-tokens/" + url.PathEscape(tokenID)
	return c.doJSON(ctx, http.MethodDelete, path, nil, key, "", nil, http.StatusNoContent)
}
