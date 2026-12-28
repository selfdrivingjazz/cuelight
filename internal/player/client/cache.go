package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

func (c *Client) SyncCache(ctx context.Context, report protocol.CacheReport) (protocol.CachePolicy, error) {
	if report.Files == nil {
		report.Files = []protocol.CacheEntry{}
	}
	var p protocol.CachePolicy
	err := c.jsonOperation(ctx, http.MethodPost, "/player/cache", nil, report, "", []int{http.StatusOK}, &p, 0)
	var status *StatusError
	if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
		return protocol.DefaultCachePolicy(), nil
	}
	return p, err
}

func (c *Client) ReleasePrefetch(ctx context.Context, id string) error {
	return c.jsonOperation(ctx, http.MethodDelete, "/player/cache/prefetch", url.Values{"lease": {id}}, nil, "", []int{http.StatusNoContent, http.StatusNotFound}, nil, 0)
}

func (c *Client) AcquirePrefetch(ctx context.Context, id string) (bool, error) {
	var lease struct {
		Granted bool `json:"granted"`
	}
	err := c.jsonOperation(ctx, http.MethodPost, "/player/cache/prefetch", url.Values{"lease": {id}}, nil, "", []int{http.StatusOK}, &lease, 0)
	var status *StatusError
	if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
		return true, nil // Legacy fixed grants have no controller-side scheduler.
	}
	return lease.Granted, err
}
