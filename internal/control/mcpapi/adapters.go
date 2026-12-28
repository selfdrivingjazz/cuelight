package mcpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/page"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/playerapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/preview"
	"github.com/selfdrivingjazz/cuelight/internal/control/profile"
	"github.com/selfdrivingjazz/cuelight/internal/control/software"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
	"github.com/selfdrivingjazz/cuelight/internal/control/usage"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

// Services are the same domain services used by the operator API, never a
// loopback HTTP client or an operator token. Project sensitive results before
// encoding: raw envelopes, settings, diagnostic payloads and QR images stay out.
type Services struct {
	EditorOrigin, EditorIngress string
	Operator                    operatorapi.Dependencies
	Media                       media.OperatorDependencies
	Usage                       *usage.Service
	Screenshots                 *preview.Service
	store                       *store.Store
	Software                    *software.Service
}

type fields = map[string]any

func (s Services) adapters() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"getResourceUsage": projected(s.usage),
		"getNodeStatus":    projected(s.status),
		"listReleases":     projected(s.releases), "getRelease": projected(s.release),
		"listProfiles": s.metadata("listProfiles"), "getProfile": projected(s.profile),
		"getNodeCapabilities": projected(s.capabilities),
		"listNodeEvents":      s.metadata("listNodeEvents"),
		"listPlaybackHistory": projected(s.playbackHistory),
		"createScreenshot":    projected(s.screenshot), "getScreenshot": projected(s.screenshot),
		"listBrowserNodes":     s.metadata("listBrowserNodes"),
		"getSoftwareOverview":  projected(s.overview),
		"listSoftwareReleases": s.metadata("listSoftwareReleases"),
		"getSoftwareRelease":   projected(s.softwareRelease),
		"listNodeSoftware":     s.metadata("listNodeSoftware"),
		"getNodeSoftware":      projected(s.nodeSoftware),
	}
}

func projected(read func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		value, err := read(r)
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, invalid), errors.Is(err, page.ErrCursorInvalid), errors.Is(err, page.ErrSortInvalid), errors.Is(err, operatorapi.ErrCursorInvalid), errors.Is(err, usage.ErrInvalidArgument), errors.Is(err, preview.ErrInvalidArgument), errors.Is(err, software.ErrInvalid):
				status = http.StatusBadRequest
			case errors.Is(err, usage.ErrForbidden), errors.Is(err, preview.ErrForbidden):
				status = http.StatusForbidden
			case errors.Is(err, profile.ErrNotFound), errors.Is(err, usage.ErrNotFound), errors.Is(err, preview.ErrNotFound), errors.Is(err, software.ErrNotFound), errors.Is(err, playerapi.ErrNotFound), errors.Is(err, pki.ErrNodeNotFound):
				status = http.StatusNotFound
			case errors.Is(err, preview.ErrIdempotencyConflict):
				status = http.StatusConflict
			}
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(value)
	}
}

func (s Services) playbackHistory(r *http.Request) (any, error) {
	q, err := page.Parse(r.URL.Query())
	if err != nil {
		return nil, invalid
	}
	p, _ := r.Context().Value(principalKey{}).(principal)
	if !allowsNode(p, q.Filters["nodeId"]) {
		return nil, usage.ErrForbidden
	}
	result, err := s.store.PlaybackHistory(r.Context(), q)
	if errors.Is(err, store.ErrHistoryFilter) {
		return nil, invalid
	}
	return result, err
}

func (s Services) metadata(operation string) http.HandlerFunc {
	return projected(func(r *http.Request) (any, error) {
		q, err := page.Parse(r.URL.Query())
		if err != nil {
			return nil, invalid
		}
		return s.store.MCPMetadataPage(r.Context(), operation, r.PathValue("nodeId"), q)
	})
}

func (s Services) usage(r *http.Request) (any, error) {
	q, err := page.Parse(r.URL.Query())
	if err != nil {
		return nil, invalid
	}
	a, _ := auth.ActorFromContext(r.Context())
	return s.Usage.Usage(r.Context(), usage.Query{ActorID: a.ID, Kind: usage.Kind(r.PathValue("kind")), ResourceID: r.PathValue("id"), Cursor: q.Cursor, Limit: q.Limit})
}

func releaseSummary(v canonical.EnvelopeV1) fields {
	return fields{"id": v.ID, "digest": v.Digest, "keyId": v.KeyID, "kind": v.Payload.Presentation.Kind, "artifactCount": len(v.Payload.Artifacts)}
}
func (s Services) releases(r *http.Request) (any, error) {
	q, err := page.Parse(r.URL.Query())
	if err != nil {
		return nil, invalid
	}
	values, err := s.Operator.ReleasePages.ListReleasesPage(r.Context(), q)
	if err != nil {
		return nil, err
	}
	items := make([]fields, len(values.Items))
	for i, v := range values.Items {
		items[i] = releaseSummary(v)
	}
	return page.Response[fields]{Items: items, Page: values.Page}, nil
}
func (s Services) release(r *http.Request) (any, error) {
	v, err := s.Operator.Releases.GetRelease(r.Context(), r.PathValue("releaseId"))
	return releaseSummary(v), err
}

func profileSummary(v profile.Profile) fields {
	return fields{"id": v.ID, "name": v.Name, "version": v.Version, "active": v.Active, "screenCount": len(v.Screens)}
}
func (s Services) profile(r *http.Request) (any, error) {
	v, err := s.Operator.Profiles.Get(r.Context(), r.PathValue("profileId"))
	if err != nil {
		return nil, err
	}
	out := profileSummary(v)
	out["etag"] = fmt.Sprintf(`"version:%d"`, v.Version)
	screens := make([]operatorapi.ProfileScreen, len(v.Screens))
	for i, screen := range v.Screens {
		screens[i] = operatorapi.ProfileScreen{NodeID: screen.NodeID, MediaID: screen.MediaID, PlaylistID: screen.PlaylistID, CompositionID: screen.CompositionID, DeliveryMode: screen.DeliveryMode, RemoteInput: screen.RemoteInput, ShowQR: screen.ShowQR}
	}
	out["screens"] = screens
	return out, nil
}

func (s Services) status(r *http.Request) (any, error) {
	report, err := s.Operator.Nodes.GetNodeStatus(r.Context(), r.PathValue("nodeId"))
	if err != nil {
		return nil, err
	}
	// Messages can contain raw player errors, URLs or storage capacity.
	// Keep the structured condition and playback evidence used by play.
	for i := range report.Conditions {
		report.Conditions[i].Message = ""
	}
	return report, nil
}

func (s Services) capabilities(r *http.Request) (any, error) {
	service, ok := s.Operator.Nodes.(operatorapi.NodeCapabilityService)
	if !ok {
		return nil, errors.New("node capability service is not configured")
	}
	v, err := service.GetNodeCapabilities(r.Context(), r.PathValue("nodeId"))
	if err != nil {
		return nil, err
	}
	out := fields{"features": v.Features, "acceptedMediaTypes": v.AcceptedMediaTypes, "outputReady": v.OutputReady, "outputStandby": v.OutputStandby}
	if p, _ := r.Context().Value(principalKey{}).(principal); p.role == "organizer" {
		out["platform"], out["architecture"] = v.Platform, v.Architecture
		out["protocolVersion"], out["rendererVersion"] = v.ProtocolVersion, v.RendererVersion
		out["softwareVersion"], out["channel"], out["updateMethod"] = v.SoftwareVersion, v.Channel, v.UpdateMethod
		out["clockReliable"], out["freeBytes"] = v.ClockReliable, v.FreeBytes
	}
	return out, nil
}

func (s Services) screenshot(r *http.Request) (any, error) {
	a, _ := auth.ActorFromContext(r.Context())
	var job preview.ScreenshotJob
	if r.Method == http.MethodPost {
		var in struct {
			NodeID     string
			Expected   preview.ExpectedPreview
			TTLSeconds int64
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || !uuid.MatchString(in.NodeID) {
			return nil, invalid
		}
		result, err := s.Screenshots.Create(r.Context(), preview.Mutation{ActorID: a.ID, IdempotencyKey: r.Header.Get("Idempotency-Key")}, preview.CreateInput{NodeID: in.NodeID, Expected: in.Expected, TTL: time.Duration(in.TTLSeconds) * time.Second})
		if err != nil {
			return nil, err
		}
		job = result.Job
	} else {
		v, err := s.Screenshots.Get(r.Context(), a.ID, r.PathValue("jobId"))
		if err != nil {
			return nil, err
		}
		job = v
	}
	return fields{"id": job.ID, "nodeId": job.NodeID, "status": job.Status, "requestedAt": job.RequestedAt, "expiresAt": job.ExpiresAt, "completionAt": job.CompletionAt}, nil
}

func softwareSummary(v software.Release) fields {
	return fields{"id": v.Version, "version": v.Version, "channel": v.Channel, "publishedAt": v.PublishedAt, "artifactCount": len(v.Artifacts), "minimumProtocolVersion": v.MinimumProtocolVersion}
}
func nodeSummary(v software.NodeStatus) fields {
	return fields{"id": v.NodeID, "nodeId": v.NodeID, "nodeName": v.NodeName, "running": v.Running, "target": v.Target, "latestAvailable": v.LatestAvailable, "status": v.Status}
}
func (s Services) overview(r *http.Request) (any, error) {
	v, err := s.Software.Overview(r.Context())
	if err != nil {
		return nil, err
	}
	out := fields{"control": v.Control, "feed": fields{"enabled": v.Feed.Enabled, "lastCheckedAt": v.Feed.LastCheckedAt, "lastSuccessAt": v.Feed.LastSuccessAt}}
	if v.Latest != nil {
		out["latest"] = softwareSummary(*v.Latest)
	}
	return out, nil
}
func (s Services) softwareRelease(r *http.Request) (any, error) {
	v, err := s.Software.Release(r.Context(), r.PathValue("version"))
	return softwareSummary(v), err
}
func (s Services) nodeSoftware(r *http.Request) (any, error) {
	v, err := s.Software.NodeStatus(r.Context(), r.PathValue("nodeId"))
	return nodeSummary(v), err
}
