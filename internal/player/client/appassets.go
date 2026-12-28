package client

import (
	"context"
	"net/http"
	"strconv"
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
	headers := http.Header{"X-Cuelight-Managed-Cache": {"2"}}
	prior := c.lastAssets.Load()
	if prior != nil {
		headers.Set("If-None-Match", `"`+prior.Signature+`"`)
	}
	var next *appassets.Envelope
	for {
		res, cancel, err := c.do(ctx, http.MethodGet, path, nil, nil, headers, "", 0)
		if err != nil {
			return nil, time.Time{}, err
		}
		page, date, err := readAssetPage(res, prior)
		res.Body.Close()
		cancel()
		if err != nil {
			return nil, time.Time{}, err
		}
		if page == nil || page == prior {
			c.lastAssets.Store(page)
			return page, date, nil
		}
		if next == nil {
			next = page
		} else if page.Signature != next.Signature || page.Manifest.V != 2 || len(page.Manifest.Assets) == 0 {
			return nil, time.Time{}, &ProtocolError{Method: http.MethodGet, Path: path, Reason: "inconsistent asset page"}
		} else {
			next.Manifest.Assets = append(next.Manifest.Assets, page.Manifest.Assets...)
		}
		offset := res.Header.Get("X-Cuelight-Next")
		if offset == "" {
			c.lastAssets.Store(next)
			return next, date, nil
		}
		n := len(next.Manifest.Assets)
		if next.Manifest.V != 2 || len(page.Manifest.Assets) != appassets.PageAssets || n >= appassets.MaxManagedAssets || strconv.Itoa(n) != offset {
			return nil, time.Time{}, &ProtocolError{Method: http.MethodGet, Path: path, Reason: "invalid asset offset"}
		}
		prior = nil
		headers.Del("If-None-Match")
		headers.Set("If-Match", `"`+next.Signature+`"`)
		headers.Set("X-Cuelight-Offset", offset)
	}
}

func readAssetPage(response *http.Response, prior *appassets.Envelope) (*appassets.Envelope, time.Time, error) {
	const path = "/player/app-assets"
	switch response.StatusCode {
	case http.StatusNotFound, http.StatusNoContent:
		return nil, time.Time{}, nil
	case http.StatusOK, http.StatusNotModified:
	default:
		return nil, time.Time{}, responseError(response, http.MethodGet, path)
	}
	date, err := http.ParseTime(response.Header.Get("Date"))
	if err != nil {
		return nil, time.Time{}, &ProtocolError{Method: http.MethodGet, Path: path, Reason: "invalid Date"}
	}
	if response.StatusCode == http.StatusNotModified {
		if prior == nil || response.Header.Get("ETag") != `"`+prior.Signature+`"` {
			return nil, time.Time{}, &ProtocolError{Method: http.MethodGet, Path: path, Reason: "invalid asset validator"}
		}
		return prior, date, nil
	}
	e, err := appassets.Decode(response.Body)
	if err != nil || len(e.Manifest.Assets) > appassets.PageAssets {
		return nil, time.Time{}, &ProtocolError{Method: http.MethodGet, Path: path, Reason: "invalid app asset envelope"}
	}
	return &e, date, nil
}
