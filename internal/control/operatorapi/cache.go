package operatorapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

// CacheOverride is one screen's departure from the fleet default. A nil field
// follows the default.
type CacheOverride struct {
	Enabled               *bool  `json:"enabled,omitempty"`
	MaxBytes              *int64 `json:"maxBytes,omitempty"`
	MinFreeBytes          *int64 `json:"minFreeBytes,omitempty"`
	BackgroundBytesPerSec *int64 `json:"backgroundBytesPerSec,omitempty"`
}

func (o CacheOverride) valid() bool {
	if o.MaxBytes != nil && *o.MaxBytes == 0 {
		return false
	}
	for _, value := range []*int64{o.MaxBytes, o.MinFreeBytes, o.BackgroundBytesPerSec} {
		if value != nil && (*value < 0 || *value > 1<<53-1) {
			return false
		}
	}
	return true
}

// CachedFile is a reported file with the library title it came from, when known.
type CachedFile struct {
	protocol.CacheEntry
	Title string `json:"title,omitempty"`
}

// CacheReport is the screen's last report with titled files.
type CacheReport struct {
	protocol.CacheReport
	Files []CachedFile `json:"files"`
}

// NodeCache is one screen's effective policy, override and last report. Report
// is absent until the screen's player has reported its cache.
type NodeCache struct {
	Supported    *bool                `json:"supported,omitempty"`
	NodeID       string               `json:"nodeId"`
	Policy       protocol.CachePolicy `json:"policy"`
	Override     CacheOverride        `json:"override"`
	Report       *CacheReport         `json:"report,omitempty"`
	ReportedAt   *time.Time           `json:"reportedAt,omitempty"`
	ClearPending bool                 `json:"clearPending"`
}

// CacheService is implemented by node repositories that persist cache policy.
type CacheService interface {
	GetCachePolicy(context.Context) (protocol.CachePolicy, error)
	PutCachePolicy(ctx context.Context, actorID string, policy protocol.CachePolicy) error
	GetNodeCache(ctx context.Context, nodeID string) (NodeCache, error)
	PutNodeCache(ctx context.Context, actorID, nodeID string, override CacheOverride) error
	ClearNodeCache(ctx context.Context, actorID, nodeID string) error
}

func (h *Handler) cacheService(w http.ResponseWriter) (CacheService, bool) {
	service, ok := h.deps.Nodes.(CacheService)
	if !ok {
		writeError(w, errors.New("node cache service is not configured"))
	}
	return service, ok
}

func (h *Handler) getCachePolicy(w http.ResponseWriter, r *http.Request) {
	service, ok := h.cacheService(w)
	if !ok {
		return
	}
	policy, err := service.GetCachePolicy(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func (h *Handler) updateCachePolicy(w http.ResponseWriter, r *http.Request) {
	var input CacheOverride
	if err := decodeJSON(w, r, h.jsonLimit(), &input); err != nil {
		writeError(w, err)
		return
	}
	if !input.valid() || input.Enabled == nil || input.MaxBytes == nil || input.MinFreeBytes == nil || input.BackgroundBytesPerSec == nil {
		writeError(w, fmt.Errorf("%w: supply all four settings, a positive cache size and nonnegative limits", ErrInvalidRequest))
		return
	}
	service, ok := h.cacheService(w)
	if !ok {
		return
	}
	policy := protocol.CachePolicy{Enabled: *input.Enabled, MaxBytes: *input.MaxBytes, MinFreeBytes: *input.MinFreeBytes, BackgroundBytesPerSec: *input.BackgroundBytesPerSec}
	actor, _ := auth.ActorFromContext(r.Context())
	if err := service.PutCachePolicy(r.Context(), actor.ID, policy); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func (h *Handler) getNodeCache(w http.ResponseWriter, r *http.Request) {
	if service, ok := h.cacheService(w); ok {
		writeNodeCache(w, r, service, http.StatusOK)
	}
}

func (h *Handler) updateNodeCache(w http.ResponseWriter, r *http.Request) {
	var input CacheOverride
	if err := decodeJSON(w, r, h.jsonLimit(), &input); err != nil {
		writeError(w, err)
		return
	}
	if !input.valid() {
		writeError(w, fmt.Errorf("%w: use a positive cache size and nonnegative limits", ErrInvalidRequest))
		return
	}
	service, ok := h.cacheService(w)
	if !ok {
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	if err := service.PutNodeCache(r.Context(), actor.ID, r.PathValue("nodeId"), input); err != nil {
		writeError(w, err)
		return
	}
	writeNodeCache(w, r, service, http.StatusOK)
}

func (h *Handler) clearNodeCache(w http.ResponseWriter, r *http.Request) {
	service, ok := h.cacheService(w)
	if !ok {
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	if err := service.ClearNodeCache(r.Context(), actor.ID, r.PathValue("nodeId")); err != nil {
		writeError(w, err)
		return
	}
	writeNodeCache(w, r, service, http.StatusAccepted)
}

func writeNodeCache(w http.ResponseWriter, r *http.Request, service CacheService, status int) {
	value, err := service.GetNodeCache(r.Context(), r.PathValue("nodeId"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, status, value)
}
