package protocol

import (
	"encoding/json"
	"net/url"
)

type ScreenPreferences struct {
	GalleryMode bool   `json:"galleryMode"`
	UIScale     string `json:"uiScale"`
}

type ScreenPreferencesPatch struct {
	GalleryMode *bool   `json:"galleryMode,omitempty"`
	UIScale     *string `json:"uiScale,omitempty"`
}

func (p ScreenPreferencesPatch) Valid() bool {
	if p.UIScale == nil {
		return p.GalleryMode != nil
	}
	switch *p.UIScale {
	case "auto", "compact", "normal", "large", "extra-large":
		return true
	default:
		return false
	}
}

type DisplayMetrics struct {
	ViewportWidth    int     `json:"viewportWidth"`
	ViewportHeight   int     `json:"viewportHeight"`
	DevicePixelRatio float64 `json:"devicePixelRatio"`
	OutputWidth      int     `json:"outputWidth,omitempty"`
	OutputHeight     int     `json:"outputHeight,omitempty"`
	DeviceClass      string  `json:"deviceClass"`
}

func (d DisplayMetrics) Valid() bool {
	switch d.DeviceClass {
	case "browser", "electron", "android", "native":
	default:
		return false
	}
	return d.ViewportWidth > 0 && d.ViewportHeight > 0 &&
		d.DevicePixelRatio > 0 && d.DevicePixelRatio <= 20 &&
		((d.OutputWidth == 0 && d.OutputHeight == 0) || (d.OutputWidth > 0 && d.OutputHeight > 0))
}

func AppScreenURL(raw string, prefs ScreenPreferences, display *DisplayMetrics) (string, error) {
	if prefs.UIScale == "" {
		prefs.UIScale = "auto"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(struct {
		Version int `json:"version"`
		ScreenPreferences
		Display *DisplayMetrics `json:"display,omitempty"`
	}{1, prefs, display})
	if err != nil {
		return "", err
	}
	// Preserve other query fields verbatim, including signed URLs.
	key := "cuelightScreenContext"
	if u.Query().Has(key) {
		q := u.Query()
		q.Set(key, string(data))
		u.RawQuery = q.Encode()
	} else {
		if u.RawQuery != "" {
			u.RawQuery += "&"
		}
		u.RawQuery += key + "=" + url.QueryEscape(string(data))
	}
	return u.String(), nil
}
