package mcpapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/webui"
)

func validateEditorConfig(d Services) error {
	if d.EditorOrigin == "" && d.EditorIngress == "" {
		return nil
	}
	u, err := url.Parse(d.EditorOrigin)
	if err != nil || u.Hostname() == "" || u.Scheme != "https" && u.Scheme != "http" || d.EditorOrigin != u.Scheme+"://"+u.Host || len(d.EditorIngress) < 32 || strings.ContainsAny(d.EditorIngress, " \t\r\n") {
		return errors.New("invalid editor origin or ingress credential")
	}
	return nil
}

func (s *service) mintEditor(ctx context.Context, p principal, e *event) (json.RawMessage, error) {
	if e.Resource == "" || p.grant == nil || p.origin != p.grant.EditorService || p.actor.ID == "" {
		return nil, denied
	}
	var token auth.CreatedToken
	err := s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Serialize the rolling quota across processes, including revoked links.
		if _, err := tx.ExecContext(ctx, `SELECT id FROM actors WHERE id=$1 FOR NO KEY UPDATE`, p.actor.ID); err != nil {
			return err
		}
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT count(*) < 5 AND EXISTS(SELECT FROM playlists WHERE id=$2)
			FROM admin_tokens WHERE actor_id=$1 AND scopes=ARRAY['library_edit'] AND created_at>now()-interval '1 hour'`, p.actor.ID, e.Resource).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return denied
		}
		var err error
		token, err = s.auth.CreateEditor(ctx, p.actor.ID)
		if err != nil {
			return err
		}
		e.Target = token.ID
		return e.record(ctx, tx, "ok")
	})
	if err != nil {
		return nil, err
	}
	// Never persist this response in the general idempotency store.
	return json.Marshal(fields{"url": s.editorOrigin + "/control/library/playlists/" + e.Resource + "#token=" + token.Secret, "tokenId": token.ID, "expiresAt": token.ExpiresAt})
}

// Only these operation IDs can reach a product handler. In particular there is
// no delegation to the REST mux, even for paths carrying media_read/write.
var editorOperations = []string{
	"listPlaylists", "getPlaylist", "createPlaylist", "updatePlaylist",
	"listMedia", "getMedia", "createMedia", "updateMedia", "deleteMedia",
	"getMediaThumbnail", "getMediaContent", "headMediaContent",
	"listAssets", "getAsset", "createUpload", "headUpload", "appendUpload", "completeUpload",
}

const editorAPI = "/control/api/v1"

var editorAsset = regexp.MustCompile(`^/control/assets/[A-Za-z0-9_-]+\.(js|css|woff2|svg)$`)

func (s *service) editorHandler(ingress string) http.Handler {
	if ingress == "" {
		return http.NotFoundHandler()
	}
	editor := http.NewServeMux()
	editor.HandleFunc("GET /session", func(w http.ResponseWriter, r *http.Request) {
		token := r.Context().Value(editorTokenKey{}).(auth.TokenMetadata)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fields{"actorId": token.ActorID, "scopes": token.Scopes, "expiresAt": token.ExpiresAt})
	})
	for _, id := range editorOperations {
		op := s.ops[id]
		editor.HandleFunc(op.Method+" "+op.Path, func(w http.ResponseWriter, r *http.Request) {
			s.serveEditorOperation(w, r, id, op)
		})
	}
	static := webui.Handler(webui.ControllerWeb)
	api := http.StripPrefix(editorAPI, editor)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		const field = "X-Cuelight-Editor-Ingress"
		// A same-host TCP proxy may connect through the machine's own LAN address.
		local, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
		peer := net.ParseIP(host)
		if err != nil || peer == nil || !peer.IsLoopback() && (local == nil || !peer.Equal(local.IP)) || len(r.Header.Values(field)) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get(field)), []byte(ingress)) != 1 || r.URL.RawPath != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		r.Header.Del(field)
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Cuelight-Editor", "1")
		w.Header().Set("Cache-Control", "no-store")
		if !strings.HasPrefix(r.URL.Path, editorAPI+"/") {
			if !editorAsset.MatchString(r.URL.Path) && !editorPage(r.URL.Path) {
				http.NotFound(w, r)
				return
			}
			static.ServeHTTP(w, r)
			return
		}
		secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || len(r.Header.Values("Authorization")) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		token, err := s.auth.AuthenticateEditor(r.Context(), secret)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		r.Header.Del("Authorization")
		api.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), editorTokenKey{}, token)))
	})
}

type editorTokenKey struct{}

func editorPage(path string) bool {
	rest, ok := strings.CutPrefix(path, "/control/library/")
	kind, id, detail := strings.Cut(rest, "/")
	return ok && (kind == "media" || kind == "playlists") && (!detail || uuid.MatchString(id))
}

func (s *service) serveEditorOperation(w http.ResponseWriter, r *http.Request, id string, op *operation) {
	token := r.Context().Value(editorTokenKey{}).(auth.TokenMetadata)
	// The product handler gets only its own required scopes, never a reusable
	// operator credential. All editors (even organizers) follow member rules.
	p := principal{origin: "library_edit", role: "member", correlation: randomID(), actor: auth.Actor{ID: token.ActorID, TokenID: token.ID, Scopes: op.Scopes}}
	ctx := auth.WithActor(r.Context(), p.actor)
	ctx = media.WithOrigin(ctx, media.Origin{EntryPoint: "editor", RequestID: p.correlation})
	args := fields{}
	for key, param := range op.Parameters {
		if param.In == "path" {
			value := r.PathValue(param.Name)
			if !uuid.MatchString(value) {
				http.NotFound(w, r)
				return
			}
			args[key] = value
		} else if param.In == "header" && r.Header.Get(param.Name) != "" {
			args[key] = r.Header.Get(param.Name)
		}
	}
	if op.ReadOnlyHint {
		if id == "headUpload" {
			var owned bool
			err := s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM uploads WHERE id=$1 AND created_by=$2)`, args["uploadId"], token.ActorID).Scan(&owned)
			})
			if err != nil || !owned {
				http.NotFound(w, r)
				return
			}
		}
		op.handler(w, r.WithContext(ctx))
		return
	}
	if len(op.ContentTypes) != 0 {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		if id == "appendUpload" {
			offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
			if err != nil || offset < 0 || len(body) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			args["data"], args["uploadOffset"] = body, offset
		} else {
			var data fields
			if json.Unmarshal(body, &data) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			args["body"] = data
		}
	}
	if id != "appendUpload" && op.validate.Validate(args) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	e := newEvent(p, op.Name, args)
	result, err := s.run(ctx, p, id, op, args, e)
	if err != nil {
		if failure := s.receipt(ctx, e, err); failure != nil {
			err = failure
		}
		status := http.StatusInternalServerError
		if code, ok := errors.AsType[StatusError](err); ok {
			status = int(code)
		} else if errors.Is(err, denied) {
			status = http.StatusForbidden
		} else if errors.Is(err, auth.ErrIdempotencyConflict) {
			status = http.StatusConflict
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(fields{"detail": message(err), "status": status})
		return
	}
	switch id {
	case "appendUpload":
		var out struct{ UploadOffset int64 }
		if json.Unmarshal(result, &out) != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Upload-Offset", strconv.FormatInt(out.UploadOffset, 10))
		w.WriteHeader(http.StatusNoContent)
	case "deleteMedia":
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "application/json")
		if op.Method == "POST" {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = w.Write(result)
	}
}
