package appaccess

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/page"
	"github.com/selfdrivingjazz/cuelight/internal/control/playlist"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

// Identity resolves the requesting node (mTLS or browser-node bearer).
type Identity func(*http.Request) (string, error)

// NewPlayerHandler serves POST /player/app-tokens for nodes.
func NewPlayerHandler(service *Service, identity Identity) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /player/app-tokens", func(w http.ResponseWriter, r *http.Request) {
		nodeID, err := identity(r)
		if err != nil || nodeID == "" {
			writeProblem(w, http.StatusUnauthorized, errors.New("node authentication required"))
			return
		}
		var input struct {
			MediaID string `json:"mediaId"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			writeError(w, ErrInvalid)
			return
		}
		token, err := service.mint(r.Context(), Grant{
			NodeID: nodeID, MediaID: strings.TrimSpace(input.MediaID),
			ManagedCache: service.AssetLaunch != nil && r.Header.Get("X-Cuelight-Managed-Cache") == "2",
		})
		if err != nil {
			writeError(w, err)
			return
		}
		// A slow request can span recovery at the same generation. Do not
		// transfer the newly enrolled player's token to the old credential.
		if current, err := identity(r); err != nil || current != nodeID {
			writeError(w, ErrUnauthorized)
			return
		}
		writeJSON(w, http.StatusCreated, withAPIURL(token, r))
	})
	return mux
}

// withAPIURL fills the API base from the request when no public URL is
// configured.
func withAPIURL(token Token, r *http.Request) Token {
	if token.APIURL == "" {
		token.APIURL = "https://" + r.Host + "/api/v1"
	}
	return token
}

type RemoteSessions interface {
	AppSession(ctx context.Context, nodeID string) (remote.SessionCreated, error)
	SetControls(ctx context.Context, nodeID string, generation int64, next remote.ControlSnapshot) error
	PollApp(ctx context.Context, nodeID, id string, generation, after int64, wait time.Duration) (remote.EventPage, error)
}

type SignalMailbox interface {
	AppChoice(context.Context, Grant, int64, func(context.Context) bool) error
	ExchangeSignals(context.Context, string, string, signals.Exchange, func(context.Context) bool) (*client.Signal, error)
}

type AppDependencies struct {
	Service *Service
	// Media serves read-only /media, /media/{id}, /media/{id}/content and
	// /media/{id}/thumbnail for the actor placed in the request context.
	Media     http.Handler
	Playlists playlist.Repository
	Remote    RemoteSessions
	Signals   SignalMailbox
}

// AppContext tells a page which screen and media item it is running as.
type AppContext struct {
	ChoiceRevision int64  `json:"choiceRevision"`
	NodeID         string `json:"nodeId"`
	NodeName       string `json:"nodeName"`
	MediaID        string `json:"mediaId"`
	Signals        bool   `json:"signals"`
}

// AppRemote is the phone remote a page may show (for example as a QR code).
type AppRemote struct {
	URL       string    `json:"url"`
	ShowQR    bool      `json:"showQr"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type remoteEventPage struct {
	ChoiceRevision int64          `json:"choiceRevision"`
	Events         []remote.Event `json:"events"`
	NextSequence   int64          `json:"nextSequence"`
	Remote         *AppRemote     `json:"remote,omitempty"`
}

// MaxRemoteWait bounds a remote event long poll.
const MaxRemoteWait = 25 * time.Second

// NewAppHandler serves the /app API for pages holding an app token.
// Every response allows any origin; credentials are bearer tokens only.
func NewAppHandler(deps AppDependencies) http.Handler {
	h := appHandler{deps}
	mux := http.NewServeMux()
	mux.HandleFunc("OPTIONS /app/", preflight)
	mux.HandleFunc("GET /app/context", h.authorized(false, h.context))
	mux.HandleFunc("POST /app/choice", h.authorized(false, h.choose))
	mux.HandleFunc("GET /app/media", h.authorized(false, h.media))
	mux.HandleFunc("GET /app/media/{mediaId}", h.authorized(false, h.media))
	mux.HandleFunc("HEAD /app/media/{mediaId}/content", h.authorized(true, h.media))
	mux.HandleFunc("GET /app/media/{mediaId}/content", h.authorized(true, h.media))
	mux.HandleFunc("GET /app/media/{mediaId}/thumbnail", h.authorized(true, h.media))
	mux.HandleFunc("GET /app/playlists", h.authorized(false, h.playlists))
	mux.HandleFunc("GET /app/playlists/{playlistId}", h.authorized(false, h.playlist))
	mux.HandleFunc("GET /app/remote/events", h.authorized(false, h.remoteEvents))
	mux.HandleFunc("POST /app/remote/controls", h.authorized(false, h.setControls))
	mux.HandleFunc("POST /app/signals:exchange", h.authorized(false, h.signals))
	mux.HandleFunc("POST /app/token:renew", h.authorized(false, h.renew))
	return WithCORS(mux)
}

// WithCORS lets any origin read responses of next. Requests carry bearer
// tokens, never cookies.
func WithCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Access-Control-Allow-Origin", "*")
		header.Set("Access-Control-Expose-Headers", "ETag, Content-Range, Accept-Ranges, Content-Length, Content-Type")
		next.ServeHTTP(w, r)
	})
}

func preflight(w http.ResponseWriter, _ *http.Request) {
	header := w.Header()
	header.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, OPTIONS")
	header.Set("Access-Control-Allow-Headers", "Authorization, Range, If-Range, If-None-Match, Content-Type")
	header.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}

type appHandler struct{ deps AppDependencies }

func (h appHandler) authorized(allowQuery bool, next func(http.ResponseWriter, *http.Request, Grant)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if value := r.Header.Get("Authorization"); len(value) > 7 && strings.EqualFold(value[:7], "Bearer ") {
			token = value[7:]
		} else if allowQuery {
			token = r.URL.Query().Get("access_token")
		}
		grant, err := h.deps.Service.Authenticate(r.Context(), token)
		if err != nil {
			writeError(w, err)
			return
		}
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "no-store")
		}
		next(w, r, grant)
	}
}

func (h appHandler) context(w http.ResponseWriter, _ *http.Request, grant Grant) {
	writeJSON(w, http.StatusOK, AppContext{NodeID: grant.NodeID, NodeName: grant.NodeName, MediaID: grant.MediaID, Signals: h.deps.Signals != nil, ChoiceRevision: grant.ChoiceRevision})
}

// media delegates to the library's media handler under /media as a
// read-only actor scoped to the app grant.
func (h appHandler) media(w http.ResponseWriter, r *http.Request, grant Grant) {
	if h.deps.Media == nil {
		writeError(w, errors.New("media handler is not configured"))
		return
	}
	forwarded := r.Clone(auth.WithActor(r.Context(), auth.Actor{ID: "app:" + grant.NodeID + ":" + grant.MediaID, Scopes: []string{"media_read"}}))
	forwarded.URL = cloneURL(r.URL)
	forwarded.URL.Path = strings.TrimPrefix(r.URL.Path, "/app")
	forwarded.URL.RawPath = ""
	query := forwarded.URL.Query()
	query.Del("access_token")
	forwarded.URL.RawQuery = query.Encode()
	forwarded.RequestURI = forwarded.URL.RequestURI()
	// The media handler decides caching for immutable content.
	w.Header().Del("Cache-Control")
	h.deps.Media.ServeHTTP(w, forwarded)
}

func cloneURL(value *url.URL) *url.URL {
	clone := *value
	return &clone
}

func (h appHandler) playlists(w http.ResponseWriter, r *http.Request, _ Grant) {
	result, err := playlist.List(r.Context(), h.deps.Playlists, r.URL.Query())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h appHandler) playlist(w http.ResponseWriter, r *http.Request, _ Grant) {
	value, err := h.deps.Playlists.Playlist(r.Context(), r.PathValue("playlistId"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", playlist.ETag(value.Version))
	writeJSON(w, http.StatusOK, value)
}

func (h appHandler) remote(ctx context.Context, nodeID string) *AppRemote {
	if h.deps.Remote == nil {
		return nil
	}
	session, err := h.deps.Remote.AppSession(ctx, nodeID)
	if err != nil {
		return nil
	}
	return &AppRemote{URL: session.RemoteURL, ShowQR: session.ShowQR, ExpiresAt: session.ExpiresAt}
}

func (h appHandler) setControls(w http.ResponseWriter, r *http.Request, grant Grant) {
	// A missing controls field is invalid; only an explicit null clears.
	next := remote.ControlSnapshot{Controls: &remote.ControlSet{}}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&next) != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, ErrInvalid)
		return
	}
	if h.deps.Remote == nil {
		writeError(w, ErrNotFound)
		return
	}
	err := h.deps.Remote.SetControls(r.Context(), grant.NodeID, grant.Generation, next)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, remote.ErrInvalid):
		writeError(w, ErrInvalid)
	case errors.Is(err, remote.ErrStale):
		writeProblem(w, http.StatusPreconditionFailed, err)
	case errors.Is(err, remote.ErrDisabled), errors.Is(err, remote.ErrSessionMissing):
		writeProblem(w, http.StatusConflict, remote.ErrDisabled)
	default:
		writeError(w, err)
	}
}

// A local key or click changes the choice without a new assignment.
func (h appHandler) choose(w http.ResponseWriter, r *http.Request, grant Grant) {
	if h.deps.Signals == nil {
		writeError(w, ErrNotFound)
		return
	}
	var in struct {
		Expected int64 `json:"expectedChoiceRevision"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF || in.Expected <= 0 {
		writeError(w, ErrInvalid)
		return
	}
	err := h.deps.Signals.AppChoice(r.Context(), grant, in.Expected, func(ctx context.Context) bool {
		current, err := h.deps.Service.Authenticate(ctx, r.Header.Get("Authorization")[7:])
		return err == nil && current.Generation == grant.Generation && current.CredentialEpoch == grant.CredentialEpoch
	})
	if errors.Is(err, signals.ErrStale) {
		writeProblem(w, http.StatusPreconditionFailed, err)
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"choiceRevision": in.Expected + 1})
}

func (h appHandler) signals(w http.ResponseWriter, r *http.Request, grant Grant) {
	exchange(w, r, h.deps.Signals, grant, func(ctx context.Context) bool {
		current, err := h.deps.Service.Authenticate(ctx, r.Header.Get("Authorization")[7:])
		return err == nil && current.NodeID == grant.NodeID && current.Generation == grant.Generation && current.MediaID == grant.MediaID
	})
}

// PlayerSignals serves both native and browser players. Unlike app bearers,
// their credentials outlive an assignment, so generation is mandatory.
func PlayerSignals(mailbox SignalMailbox, identity Identity) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		node, err := identity(r)
		if err != nil || node == "" {
			writeError(w, ErrUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		exchange(w, r, mailbox, Grant{NodeID: node}, func(ctx context.Context) bool {
			current, err := identity(r.WithContext(ctx))
			return err == nil && current == node
		})
	}
}

func exchange(w http.ResponseWriter, r *http.Request, mailbox SignalMailbox, grant Grant, authorized func(context.Context) bool) {
	if mailbox == nil {
		writeError(w, ErrNotFound)
		return
	}
	x := &signals.Exchange{WaitSeconds: 10, Generation: grant.Generation}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&x) != nil || x == nil || decoder.Decode(new(any)) != io.EOF || !x.Valid() {
		writeError(w, ErrInvalid)
		return
	}
	if x.Generation == 0 {
		writeError(w, ErrInvalid)
		return
	}
	if grant.Generation != 0 && grant.Generation != x.Generation {
		writeProblem(w, http.StatusConflict, signals.ErrStale)
		return
	}
	cmd, err := mailbox.ExchangeSignals(r.Context(), grant.NodeID, grant.MediaID, *x, authorized)
	switch {
	case errors.Is(err, signals.ErrStale):
		writeProblem(w, http.StatusConflict, err)
	case err != nil:
		writeError(w, err)
	case !authorized(r.Context()):
		writeError(w, ErrUnauthorized)
	default:
		page := client.SignalPage{Signal: cmd, Generation: x.Generation, ChoiceRevision: grant.ChoiceRevision}
		if cmd != nil && grant.Generation != 0 {
			page.ChoiceRevision = cmd.ChoiceRevision
		}
		writeJSON(w, http.StatusOK, page)
	}
}

func (h appHandler) remoteEvents(w http.ResponseWriter, r *http.Request, grant Grant) {
	query := r.URL.Query()
	after, err := strconv.ParseInt(defaultValue(query.Get("after"), "0"), 10, 64)
	if err != nil || after < 0 {
		writeError(w, ErrInvalid)
		return
	}
	seconds, err := strconv.Atoi(defaultValue(query.Get("waitSeconds"), "0"))
	wait := time.Duration(seconds) * time.Second
	if err != nil || wait < 0 || wait > MaxRemoteWait {
		writeError(w, ErrInvalid)
		return
	}
	response := remoteEventPage{Events: []remote.Event{}, NextSequence: after, ChoiceRevision: grant.ChoiceRevision}
	var session remote.SessionCreated
	sessionErr := remote.ErrSessionMissing
	if h.deps.Remote != nil {
		session, sessionErr = h.deps.Remote.AppSession(r.Context(), grant.NodeID)
	}
	if sessionErr == nil {
		events, err := h.deps.Remote.PollApp(r.Context(), grant.NodeID, session.ID, grant.Generation, after, wait)
		switch {
		case err == nil:
			response.Events, response.NextSequence = events.Events, events.NextSequence
			if events.ChoiceRevision > 0 {
				response.ChoiceRevision = events.ChoiceRevision
			}
		case errors.Is(err, remote.ErrSessionMissing), errors.Is(err, remote.ErrExpired):
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return
		default:
			writeError(w, err)
			return
		}
	} else if wait > 0 {
		// No active session: hold the poll so the page does not spin.
		timer := time.NewTimer(wait)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	// A poll begun by the previous app must not receive the next app's input.
	if wait > 0 {
		current, err := h.deps.Service.Authenticate(r.Context(), r.Header.Get("Authorization")[7:])
		if err != nil {
			writeError(w, err)
			return
		}
		if current.Generation != grant.Generation {
			writeError(w, ErrUnauthorized)
			return
		}
		if len(response.Events) == 0 {
			response.ChoiceRevision = current.ChoiceRevision
		}
	}
	response.Remote = h.remote(r.Context(), grant.NodeID)
	writeJSON(w, http.StatusOK, response)
}

func (h appHandler) renew(w http.ResponseWriter, r *http.Request, grant Grant) {
	token, err := h.deps.Service.Renew(r.Context(), grant)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, withAPIURL(token, r))
}

func defaultValue(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalid), errors.Is(err, playlist.ErrInvalidArgument), errors.Is(err, page.ErrCursorInvalid), errors.Is(err, page.ErrLimitInvalid), errors.Is(err, page.ErrOrderInvalid):
		writeProblem(w, http.StatusBadRequest, err)
	case errors.Is(err, ErrUnauthorized):
		writeProblem(w, http.StatusUnauthorized, err)
	case errors.Is(err, ErrForbidden):
		writeProblem(w, http.StatusForbidden, err)
	case errors.Is(err, ErrNotFound), errors.Is(err, playlist.ErrNotFound):
		writeProblem(w, http.StatusNotFound, err)
	default:
		writeProblem(w, http.StatusInternalServerError, errors.New("app request failed"))
	}
}

func writeProblem(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": http.StatusText(status), "status": status, "detail": err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
