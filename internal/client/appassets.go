package client

import (
	"context"
	"net/http"
	"net/url"
)

type AppAssetScope struct {
	AppMediaID   string   `json:"appMediaId"`
	AppOrigin    string   `json:"appOrigin"`
	DeploymentID string   `json:"deploymentId"`
	MediaIDs     []string `json:"mediaIds,omitempty"`
	ReadyFiles   bool     `json:"readyFiles,omitempty"`
}

type AppAssetToken struct {
	ID           string `json:"id"`
	Token        string `json:"token"`
	DeploymentID string `json:"deploymentId"`
}

func (c *Client) CreateAppAssetGrant(ctx context.Context, scope AppAssetScope) (AppAssetToken, error) {
	var token AppAssetToken
	err := c.doJSON(ctx, http.MethodPost, "/app-assets/grants", scope, "", "", &token, http.StatusCreated)
	return token, err
}

type AppAssetGrant struct {
	ID string `json:"id"`
	AppAssetScope
}

func (c *Client) ListAppAssetGrants(ctx context.Context) ([]AppAssetGrant, error) {
	var response struct {
		Items []AppAssetGrant `json:"items"`
	}
	err := c.doJSON(ctx, http.MethodGet, "/app-assets/grants", nil, "", "", &response, http.StatusOK)
	return response.Items, err
}

func (c *Client) RevokeAppAssetGrant(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/app-assets/grants/"+url.PathEscape(id), nil, "", "", nil, http.StatusNoContent)
}
