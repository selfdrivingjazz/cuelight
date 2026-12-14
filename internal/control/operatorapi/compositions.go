package operatorapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/compositions"
)

func compositionMutation(r *http.Request, key string, expected int64) compositions.Mutation {
	actor, _ := auth.ActorFromContext(r.Context())
	return compositions.Mutation{ActorID: actor.ID, IdempotencyKey: key, ExpectedVersion: expected, Now: time.Now().UTC()}
}

func (h *Handler) compositions() (compositions.Repository, error) {
	if h.deps.Compositions == nil {
		return nil, errors.New("composition repository is not configured")
	}
	return h.deps.Compositions, nil
}

func (h *Handler) listCompositions(w http.ResponseWriter, r *http.Request) {
	repository, err := h.compositions()
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := compositions.List(r.Context(), repository, r.URL.Query())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) createComposition(w http.ResponseWriter, r *http.Request) {
	key, err := idempotencyKey(r)
	if err != nil {
		writeError(w, err)
		return
	}
	repository, err := h.compositions()
	if err != nil {
		writeError(w, err)
		return
	}
	var input compositions.Input
	if err := decodeJSON(w, r, h.jsonLimit(), &input); err != nil {
		writeError(w, err)
		return
	}
	result, err := repository.CreateComposition(r.Context(), compositionMutation(r, key, 0), input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", compositions.ETag(result.Version))
	writeJSON(w, http.StatusCreated, result)
}

func (h *Handler) getComposition(w http.ResponseWriter, r *http.Request) {
	repository, err := h.compositions()
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := repository.Composition(r.Context(), r.PathValue("compositionId"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", compositions.ETag(result.Version))
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) updateComposition(w http.ResponseWriter, r *http.Request) {
	version, err := playlistIfMatch(r)
	if err != nil {
		writeError(w, err)
		return
	}
	repository, err := h.compositions()
	if err != nil {
		writeError(w, err)
		return
	}
	var input compositions.Input
	if err := decodeJSON(w, r, h.jsonLimit(), &input); err != nil {
		writeError(w, err)
		return
	}
	result, err := repository.UpdateComposition(r.Context(), compositionMutation(r, "", version), r.PathValue("compositionId"), input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", compositions.ETag(result.Version))
	writeJSON(w, http.StatusOK, result)
}

// deleteComposition honors an optional If-Match; without one any version is
// deleted.
func (h *Handler) deleteComposition(w http.ResponseWriter, r *http.Request) {
	var version int64
	if strings.TrimSpace(r.Header.Get("If-Match")) != "" {
		var err error
		if version, err = playlistIfMatch(r); err != nil {
			writeError(w, err)
			return
		}
	}
	repository, err := h.compositions()
	if err != nil {
		writeError(w, err)
		return
	}
	if err := repository.DeleteComposition(r.Context(), compositionMutation(r, "", version), r.PathValue("compositionId")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
