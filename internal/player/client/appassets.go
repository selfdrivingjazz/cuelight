package client

import (
	"context"
	"net/http"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
)

// ClockTrusted compares wall time to an authenticated control response.
func ClockTrusted(now, server time.Time) bool {
	return !server.IsZero() && now.UTC().Sub(server).Abs() <= 30*time.Second
}

// GetAppAssets returns nil on explicit withdrawal or an unsupported control.
// Date is the authenticated control clock, never supplied by the web page.
func (c *Client) GetAppAssets(ctx context.Context) (*appassets.Envelope, time.Time, error) {
	const path = "/player/app-assets"
	response, cancel, err := c.do(ctx, http.MethodGet, path, nil, nil, nil, "", 0)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer cancel()
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound, http.StatusNoContent:
		return nil, time.Time{}, nil
	case http.StatusOK:
	default:
		return nil, time.Time{}, responseError(response, http.MethodGet, path)
	}
	date, err := http.ParseTime(response.Header.Get("Date"))
	if err != nil {
		return nil, time.Time{}, &ProtocolError{Method: http.MethodGet, Path: path, Reason: "invalid Date"}
	}
	e, err := appassets.Decode(response.Body)
	if err != nil {
		return nil, time.Time{}, &ProtocolError{Method: http.MethodGet, Path: path, Reason: "invalid app asset envelope"}
	}
	return &e, date, nil
}
