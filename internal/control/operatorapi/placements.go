package operatorapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

// PlacementService is implemented by placement.Service.
type PlacementService interface {
	Snapshot(ctx context.Context, nodeID string, principal placement.Principal) (protocol.PlacementSnapshot, error)
	Post(ctx context.Context, nodeID, zoneID string, principal placement.Principal, idempotencyKey string, input placement.PostInput) (protocol.Placement, error)
	Delete(ctx context.Context, nodeID, placementID string, principal placement.Principal, idempotencyKey string) error
	Clear(ctx context.Context, nodeID, actorID, idempotencyKey string) error
	Principal(ctx context.Context, actor auth.Actor, nodeID string) (placement.Principal, error)
	IssueToken(ctx context.Context, actorID, nodeID string, input placement.TokenInput) (placement.IssuedToken, error)
	ListTokens(ctx context.Context, nodeID string) ([]placement.TokenInfo, error)
	RevokeToken(ctx context.Context, nodeID, tokenID string) error
}

// PlacementTokenList is the secret-free listing of a node's placement tokens.
type PlacementTokenList struct {
	Items []placement.TokenInfo `json:"items"`
}

// placementAgent reports a placement token credential. Such credentials are
// accepted only by placementRoute handlers, never by operator routes.
func placementAgent(actor auth.Actor) bool {
	return slices.Contains(actor.Scopes, placement.Scope)
}

// placementRoute authenticates an operator holding scope, or a placement
// token whose grant covers the path's node. Grants are further enforced per
// zone, kind, TTL and expiry by the placement service.
func (h *Handler) placementRoute(scope string, fn func(http.ResponseWriter, *http.Request, placement.Principal)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.deps.Placements == nil {
			writeError(w, errors.New("placement service is not configured"))
			return
		}
		actor, err := h.deps.authenticateCredential(r, "")
		if err != nil {
			writeError(w, err)
			return
		}
		var principal placement.Principal
		switch {
		case placementAgent(actor):
			principal, err = h.deps.Placements.Principal(r.Context(), actor, r.PathValue("nodeId"))
		case slices.Contains(actor.Scopes, scope):
			principal = placement.Principal{ActorID: actor.ID, TokenID: actor.TokenID}
			err = h.authorize(actor, scope, r)
		default:
			err = fmt.Errorf("%w: %s", ErrForbidden, scope)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		fn(w, r.WithContext(auth.WithActor(r.Context(), actor)), principal)
	})
}

func (h *Handler) getPlacements(w http.ResponseWriter, r *http.Request, principal placement.Principal) {
	snapshot, err := h.deps.Placements.Snapshot(r.Context(), r.PathValue("nodeId"), principal)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, snapshot)
}

func (h *Handler) postPlacement(w http.ResponseWriter, r *http.Request, principal placement.Principal) {
	key, err := idempotencyKey(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var input placement.PostInput
	if err := decodeJSON(w, r, h.jsonLimit(), &input); err != nil {
		writeError(w, err)
		return
	}
	result, err := h.deps.Placements.Post(r.Context(), r.PathValue("nodeId"), r.PathValue("zoneId"), principal, key, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (h *Handler) deletePlacement(w http.ResponseWriter, r *http.Request, principal placement.Principal) {
	key, err := idempotencyKey(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.deps.Placements.Delete(r.Context(), r.PathValue("nodeId"), r.PathValue("placementId"), principal, key); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) clearPlacements(w http.ResponseWriter, r *http.Request) {
	key, err := idempotencyKey(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.deps.Placements == nil {
		writeError(w, errors.New("placement service is not configured"))
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	if err := h.deps.Placements.Clear(r.Context(), r.PathValue("nodeId"), actor.ID, key); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// createPlacementToken requires assignment_write or security_admin. The
// secret is returned once and never stored, so the request is not
// replayable; an Idempotency-Key header is accepted but not required.
func (h *Handler) createPlacementToken(w http.ResponseWriter, r *http.Request) {
	if h.deps.Placements == nil {
		writeError(w, errors.New("placement service is not configured"))
		return
	}
	actor, err := h.deps.authenticate(r, "")
	if err != nil {
		writeError(w, err)
		return
	}
	scope := ScopeAssignmentWrite
	if !slices.Contains(actor.Scopes, scope) {
		scope = ScopeSecurityAdmin
	}
	if !slices.Contains(actor.Scopes, scope) {
		writeError(w, fmt.Errorf("%w: %s or %s", ErrForbidden, ScopeAssignmentWrite, ScopeSecurityAdmin))
		return
	}
	if err := h.authorize(actor, scope, r); err != nil {
		writeError(w, err)
		return
	}
	var input placement.TokenInput
	if err := decodeJSON(w, r, h.jsonLimit(), &input); err != nil {
		writeError(w, err)
		return
	}
	result, err := h.deps.Placements.IssueToken(r.Context(), actor.ID, r.PathValue("nodeId"), input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, result)
}

func (h *Handler) listPlacementTokens(w http.ResponseWriter, r *http.Request) {
	if h.deps.Placements == nil {
		writeError(w, errors.New("placement service is not configured"))
		return
	}
	items, err := h.deps.Placements.ListTokens(r.Context(), r.PathValue("nodeId"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, PlacementTokenList{Items: items})
}

func (h *Handler) revokePlacementToken(w http.ResponseWriter, r *http.Request) {
	if _, err := idempotencyKey(r); err != nil {
		writeError(w, err)
		return
	}
	if h.deps.Placements == nil {
		writeError(w, errors.New("placement service is not configured"))
		return
	}
	if err := h.deps.Placements.RevokeToken(r.Context(), r.PathValue("nodeId"), r.PathValue("tokenId")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
