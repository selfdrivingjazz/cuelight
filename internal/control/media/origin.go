package media

import (
	"context"
	"net/url"
	"regexp"
	"strings"
)

// The authenticated transport supplies identity and correlation. Clients may
// label an automated ingest but never supply the uploader or requester.
type SourceInfo struct {
	EntryPoint    string `json:"entryPoint,omitempty"`
	SourceURL     string `json:"sourceUrl,omitempty"`
	GenerationRef string `json:"generationRef,omitempty"`
}
type Origin struct {
	EntryPoint, RequestID, SourceURL, GenerationRef string
	Transport                                       string `json:"-"`
}
type originKey struct{}

func WithOrigin(ctx context.Context, o Origin) context.Context {
	return context.WithValue(ctx, originKey{}, o)
}
func ImportOrigin(ctx context.Context) Origin {
	if o, ok := ctx.Value(originKey{}).(Origin); ok {
		return o
	}
	return Origin{EntryPoint: "cli"}
}

var reference = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (info SourceInfo) Apply(ctx context.Context) context.Context {
	o := ImportOrigin(ctx)
	if o.EntryPoint == "mcp" && strings.HasPrefix(o.Transport, "service:") && info.EntryPoint == "chiba-generated" {
		o.EntryPoint = info.EntryPoint
		if reference.MatchString(info.GenerationRef) {
			o.GenerationRef = info.GenerationRef
		}
	} else if o.EntryPoint == "cli" && (info.EntryPoint == "pleometric" || info.EntryPoint == "dashboard") {
		o.EntryPoint = info.EntryPoint
	}
	if o.SourceURL == "" {
		o.SourceURL = SafeSource(info.SourceURL)
	}
	return WithOrigin(ctx, o)
}
func SafeSource(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}
