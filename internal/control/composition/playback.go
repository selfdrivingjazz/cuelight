package composition

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/page"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
)

func mountPlayback(api *http.ServeMux, repo *store.Store, d operatorapi.Dependencies) {
	api.Handle("GET /imports", d.MiddlewareForScope(operatorapi.ScopeMediaRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var before int64
		if raw := r.URL.Query().Get("before"); raw != "" {
			var err error
			before, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || before <= 0 {
				playbackResponse(w, nil, assignment.ErrInvalidAssignment)
				return
			}
		}
		data, err := repo.Imports(r.Context(), before)
		playbackResponse(w, data, err)
	})))
	api.Handle("GET /playback-history", d.MiddlewareForScope(operatorapi.ScopeAssignmentRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, err := page.Parse(r.URL.Query())
		if err != nil {
			playbackResponse(w, nil, store.ErrHistoryFilter)
			return
		}
		history, err := repo.PlaybackHistory(r.Context(), q)
		if err != nil {
			playbackResponse(w, nil, err)
			return
		}
		data, err := json.Marshal(history)
		playbackResponse(w, data, err)
	})))
	api.Handle("GET /nodes/{nodeId}/now-playing", d.MiddlewareForScope(operatorapi.ScopeAssignmentRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := repo.NowPlaying(r.Context(), r.PathValue("nodeId"))
		playbackResponse(w, data, err)
	})))
	api.Handle("PUT /nodes/{nodeId}/override", d.MiddlewareForScope(operatorapi.ScopeAssignmentWrite, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			store.ReturnPolicy
			MediaID                string
			ExpectedGeneration     int64
			ExpectedChoiceRevision int64
		}
		if !readPlayback(w, r, &in) || in.MediaID == "" || in.ExpectedGeneration <= 0 || in.ExpectedChoiceRevision <= 0 || in.Validate() != nil {
			playbackResponse(w, nil, assignment.ErrInvalidAssignment)
			return
		}
		actor, _ := auth.ActorFromContext(r.Context())
		id, err := newUUID()
		if err != nil {
			playbackResponse(w, nil, err)
			return
		}
		ctx := store.WithPlayback(r.Context(), store.PlaybackRequest{Route: "dashboard", ID: id, Policy: &in.ReturnPolicy, ExpectedChoiceRevision: &in.ExpectedChoiceRevision})
		_, err = d.Assigner.AssignTarget(ctx, assignment.Mutation{ActorID: actor.ID, IdempotencyKey: id}, r.PathValue("nodeId"), assignment.Target{MediaID: in.MediaID, ExpectedGeneration: &in.ExpectedGeneration, DeliveryMode: assignment.DeliveryStream})
		playbackResponse(w, nil, err)
	})))
	api.Handle("DELETE /nodes/{nodeId}/override", d.MiddlewareForScope(operatorapi.ScopeAssignmentWrite, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation, err := strconv.ParseInt(r.URL.Query().Get("expectedGeneration"), 10, 64)
		revision, revisionErr := strconv.ParseInt(r.URL.Query().Get("expectedChoiceRevision"), 10, 64)
		if err != nil || generation <= 0 || revisionErr != nil || revision <= 0 {
			playbackResponse(w, nil, assignment.ErrInvalidAssignment)
			return
		}
		actor, _ := auth.ActorFromContext(r.Context())
		ctx := store.WithPlayback(r.Context(), store.PlaybackRequest{Route: "dashboard", ExpectedChoiceRevision: &revision})
		_, changed, err := repo.ClearOverride(ctx, r.PathValue("nodeId"), generation, actor.ID, "cleared", "")
		if err == nil && !changed {
			err = assignment.ErrGenerationConflict
		}
		playbackResponse(w, nil, err)
	})))
	api.Handle("POST /nodes/{nodeId}/override/adopt", d.MiddlewareForScope(operatorapi.ScopeSecurityAdmin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			BaseMediaID            string
			ExpectedGeneration     int64
			ExpectedChoiceRevision int64
		}
		if !readPlayback(w, r, &in) || in.BaseMediaID == "" || in.ExpectedGeneration <= 0 || in.ExpectedChoiceRevision <= 0 {
			playbackResponse(w, nil, assignment.ErrInvalidAssignment)
			return
		}
		playbackResponse(w, nil, repo.AdoptOverride(r.Context(), r.PathValue("nodeId"), in.BaseMediaID, in.ExpectedGeneration, in.ExpectedChoiceRevision))
	})))
}

func readPlayback(w http.ResponseWriter, r *http.Request, in any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	return dec.Decode(in) == nil && dec.Decode(new(any)) == io.EOF
}
func playbackResponse(w http.ResponseWriter, data json.RawMessage, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		code, detail := 500, "Could not update playback."
		switch {
		case errors.Is(err, store.ErrHistoryFilter), errors.Is(err, page.ErrCursorInvalid):
			code, detail = 400, "Check the screen or media ID, dates and page cursor."
		case errors.Is(err, assignment.ErrInvalidAssignment):
			code, detail = 400, "Check the screen, media and return time."
		case errors.Is(err, assignment.ErrGenerationConflict):
			code, detail = 409, "The assignment changed. Refresh and try again."
		case errors.Is(err, assignment.ErrTargetNotFound), errors.Is(err, pki.ErrNodeNotFound):
			code, detail = 404, "Screen or media not found."
		case errors.Is(err, store.ErrRateLimited):
			code, detail = 429, "Too many requests. Try again in a moment."
		case errors.Is(err, store.ErrNoBase), errors.Is(err, store.ErrDuration):
			code, detail = 409, err.Error()
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": code, "detail": detail})
		return
	}
	if data == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}
