package composition

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type cacheRepository interface {
	SyncCache(context.Context, string, protocol.CacheReport) (protocol.CachePolicy, error)
	CacheAllowed(context.Context, string, time.Duration) (bool, error)
}

type cacheHandler struct {
	native appaccess.Identity
	store  cacheRepository
	mu     sync.Mutex
	leases [2]struct {
		node, id string
		until    time.Time
	}
}

func validReport(r *protocol.CacheReport) bool {
	if len(r.Files) > protocol.MaxCacheEntries || len(r.LastError) > 256 || len(r.ClearedID) > 36 ||
		min(r.UsedBytes, r.ReservedBytes, r.FreeBytes, r.BudgetBytes, r.BytesFetched, r.BytesServed, r.ReclaimedBytes, r.ProtectedBytes) < 0 {
		return false
	}
	for _, file := range r.Files {
		if release.ValidateDigest(file.Digest) != nil || file.Bytes < 0 || (file.State != "ready" && file.State != "partial" && file.State != "pinned") {
			return false
		}
	}
	return true
}

func (h *cacheHandler) sync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	node, err := h.native(r)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var report protocol.CacheReport
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&report) != nil || dec.Decode(new(any)) != io.EOF || !validReport(&report) {
		http.Error(w, "Invalid cache report", http.StatusBadRequest)
		return
	}
	policy, err := h.store.SyncCache(r.Context(), node, report)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(policy)
}

// Leases only pace optional traffic. Active playback must never queue here.
// A disconnected node releases its slot without a cleanup request.
func (h *cacheHandler) acquire(node, id string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	free := -1
	for i, slot := range h.leases {
		if slot.node == node {
			free = i
			break
		}
		if !now.Before(slot.until) {
			free = i
		}
	}
	if free == -1 {
		return false
	}
	h.leases[free].node, h.leases[free].id = node, id
	h.leases[free].until = now.Add(25 * time.Second)
	return true
}

func (h *cacheHandler) release(node, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, slot := range h.leases {
		if slot.node == node && slot.id == id {
			h.leases[i].until = time.Time{}
			return
		}
	}
}

func (h *cacheHandler) prefetch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	node, err := h.native(r)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	id := r.URL.Query().Get("lease")
	if id == "" || len(id) > 64 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodDelete {
		h.release(node, id)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	allowed, err := h.store.CacheAllowed(r.Context(), node, 2*time.Minute)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"granted": allowed && h.acquire(node, id, time.Now())})
}
