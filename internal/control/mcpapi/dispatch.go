package mcpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/importer"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
)

type StatusError int

func (e StatusError) Error() string { return http.StatusText(int(e)) }

const (
	conflict StatusError = 409
	notFound StatusError = 404
	tooLarge StatusError = 413
)

var screenChanged = errors.New("The screen changed. Check it before playing again.")

func message(err error) string {
	if failure, ok := errors.AsType[*importer.HTTPError](err); ok {
		err = StatusError(failure.Status)
	}
	var status StatusError
	switch {
	case errors.Is(err, store.ErrNoBase), errors.Is(err, store.ErrDuration):
		return err.Error()
	case errors.Is(err, screenChanged):
		return screenChanged.Error()
	case errors.Is(err, denied):
		return denied.Error()
	case errors.Is(err, invalid):
		return invalid.Error()
	case errors.Is(err, conflict), errors.Is(err, StatusError(412)), errors.Is(err, auth.ErrIdempotencyConflict):
		return "Conflict. Check references, versions and idempotency keys."
	case errors.Is(err, tooLarge):
		return "Request or result too large. Use a smaller page or chunk."
	case errors.As(err, &status) && status < 500:
		return status.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "Timed out. Check the current state before retrying."
	}
	if reason := importer.Message(err); reason != "" {
		return reason
	}
	return "Cuelight could not complete the request."
}
func text(x any) string                { v, _ := x.(string); return v }
func arrayValue(x any) []any           { v, _ := x.([]any); return v }
func objectValue(x any) map[string]any { v, _ := x.(map[string]any); return v }

var imports = importer.New()

// The import-only grant can run this fixed workflow, never a general library
// operation. Each write keeps the requester's identity and the same correlation.
func (s *service) runImport(ctx context.Context, p principal, id string, args map[string]any) (json.RawMessage, error) {
	var policy store.ReturnPolicy
	if id == "play" {
		if args["nodeId"] != nil || args["expectedGeneration"] != nil || args["expectedChoiceRevision"] != nil {
			if validID(args["nodeId"]) == "" || args["expectedGeneration"] == nil || args["expectedChoiceRevision"] == nil || args["mediaId"] == nil || args["override"] == false {
				return nil, invalid
			}
		}
		raw, err := json.Marshal(args)
		if err != nil || json.Unmarshal(raw, &policy) != nil || policy.Validate() != nil || (args["override"] == false && policy != (store.ReturnPolicy{})) || (args["mediaId"] != nil && validID(args["mediaId"]) == "") {
			return nil, invalid
		}
	}
	if source := text(args["url"]); source != "" {
		ctx = media.WithOrigin(ctx, media.Origin{EntryPoint: "mcp-import", RequestID: p.correlation, SourceURL: media.SafeSource(source), Transport: p.origin})
	}
	call := func(ctx context.Context, sub string, input map[string]any) (json.RawMessage, error) {
		switch sub {
		case "uploadedVideo":
			item, err := s.store.UploadedVideo(ctx, text(input["digest"]))
			if err == nil && item.ID != "" {
				err = s.store.RecordMediaImport(ctx, item.ID, p.actor.ID)
			}
			if err != nil {
				return nil, err
			}
			return json.Marshal(item)
		case "createMedia", "createUpload", "appendUpload", "completeUpload":
		case "getMedia":
			if id != "play" || text(args["mediaId"]) == "" || args["mediaId"] != input["mediaId"] {
				return nil, denied
			}
		case "listNodes", "getNodeStatus", "putNodeAssignment":
			if id != "play" {
				return nil, denied
			}
			if sub == "putNodeAssignment" {
				// Captured by findNode before any network import, even for
				// permanent plays using the normal assignment endpoint.
				revision := input["expectedChoiceRevision"].(int64)
				delete(input, "expectedChoiceRevision")
				req := store.PlaybackRequest{Route: p.origin + ":play", ID: p.correlation, ExpectedChoiceRevision: &revision}
				if args["override"] != false {
					if !allowsNode(p, text(input["nodeId"])) {
						return nil, denied
					}
					req.Policy = &policy
					return s.playMedia(ctx, p, input, args, req)
				}
				ctx = store.WithPlayback(ctx, req)
			}
		default:
			return nil, denied
		}
		op := s.ops[sub]
		a := p.actor
		a.Scopes = op.Scopes
		ctx = auth.WithActor(ctx, a)
		e := newEvent(p, op.Name, input)
		out, err := s.run(ctx, p, sub, op, input, e)
		if err != nil {
			if failure := s.receipt(ctx, e, err); failure != nil {
				return nil, failure
			}
			if status, ok := errors.AsType[StatusError](err); ok {
				return nil, &importer.HTTPError{Status: int(status)}
			}
		}
		return out, err
	}
	if id == "play" {
		out, err := imports.Play(ctx, call, text(args["node"]), text(args["url"]), text(args["mediaId"]))
		if args["expectedGeneration"] != nil && errors.Is(err, importer.ErrNodeName) {
			return nil, screenChanged
		}
		return out, err
	}
	return imports.Import(ctx, call, text(args["url"]), text(args["frameOrigin"]))
}

var pagePrefix = regexp.MustCompile(`^https://[a-z0-9.-]+(:[0-9]+)?/([a-zA-Z0-9_-]+/)+$`)
var pagePath = regexp.MustCompile(`^[0-9a-f]{64}/index\.html$`)

// Only the configured signing bridge can register an immutable page. Never
// extend this exception to imports, arbitrary nested URLs or media updates.
func generatedPage(p principal, id string, body map[string]any) bool {
	g := p.grant
	if g == nil || g.PageService == "" || p.origin != g.PageService || p.role == "kiosk" ||
		id != "createMedia" || body["kind"] != "web" || body["appAccess"] != false ||
		body["entryPoint"] != "chiba-generated" || !uuid.MatchString(text(body["generationRef"])) {
		return false
	}
	raw, ok := body["url"].(string)
	if !ok || !pagePrefix.MatchString(g.PagePrefix) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Scheme != "https" || strings.HasSuffix(u.Hostname(), ".") {
		return false
	}
	// Rebuild from the decoded path. Only the canonical spelling is eligible.
	canonical := "https://" + strings.ToLower(u.Host) + path.Clean(u.Path)
	suffix, underPrefix := strings.CutPrefix(canonical, g.PagePrefix)
	return raw == canonical && underPrefix && pagePath.MatchString(suffix)
}

func (s *service) run(ctx context.Context, p principal, id string, op *operation, args map[string]any, e *event) (json.RawMessage, error) {
	r, body, err := op.request(ctx, args)
	if err != nil {
		return nil, err
	}
	if op.ReadOnlyHint {
		return op.execute(r)
	}
	if p.delegated() {
		if body["appAccess"] == true || id == "updateMedia" && body["appAccess"] != nil {
			return nil, denied
		}
		if id == "createUpload" {
			length, _ := body["length"].(float64)
			if length > 256<<20 {
				return nil, tooLarge
			}
		}
		check := func(obj map[string]any) bool {
			v, ok := obj["url"].(string)
			return !ok || len(v) <= 2048 && importer.ValidateURL(ctx, v) == nil
		}
		if (!generatedPage(p, id, body) && !check(body)) || !check(objectValue(body["content"])) {
			return nil, denied
		}
		for _, layer := range arrayValue(body["layers"]) {
			if !check(objectValue(objectValue(layer)["content"])) {
				return nil, denied
			}
		}
	}
	var result json.RawMessage
	mutate := func(ctx context.Context, tx *sql.Tx) error {
		if err := e.before(ctx, tx, p, id, r, body); err != nil {
			return err
		}
		result, err = op.execute(r.WithContext(ctx))
		if err != nil {
			return err
		}
		if err = e.after(ctx, tx, id, result, p); err != nil {
			return err
		}
		return e.record(ctx, tx, "ok")
	}
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		normalized, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		resp, _, err := s.replay.Execute(auth.WithIdempotencyKey(ctx, key), "mcp."+op.Name, normalized, func(ctx context.Context) (auth.IdempotentResponse, error) {
			err := s.store.MCPTransaction(ctx, mutate)
			return auth.IdempotentResponse{Status: 200, Body: result}, err
		})
		return resp.Body, err
	}
	err = s.store.MCPTransaction(ctx, mutate)
	return result, err
}

// Path values go to typed handler slots, never to a URL router. The only
// request path is the constant template, used for the resource authorizer.
func (op *operation) request(ctx context.Context, args map[string]any) (*http.Request, map[string]any, error) {
	var payload []byte
	var err error
	var body map[string]any
	if data, ok := args["data"]; ok {
		switch x := data.(type) {
		case []byte:
			payload = x
		case string:
			payload, err = base64.StdEncoding.Strict().DecodeString(x)
		default:
			return nil, nil, invalid
		}
		if err != nil {
			return nil, nil, invalid
		}
	} else if input, ok := args["body"]; ok {
		payload, err = json.Marshal(input)
		if err != nil {
			return nil, nil, invalid
		}
		body = objectValue(input)
		if body == nil {
			if err = json.Unmarshal(payload, &body); err != nil {
				return nil, nil, invalid
			}
		}
	}
	r, err := http.NewRequestWithContext(ctx, op.Method, op.Path, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	if len(op.ContentTypes) > 0 {
		r.Header.Set("Content-Type", op.ContentTypes[0])
	}
	q := url.Values{}
	for key, parameter := range op.Parameters {
		v, ok := args[key]
		if !ok {
			continue
		}
		switch parameter.In {
		case "path":
			if key != "zoneId" && key != "kind" && key != "version" && validID(v) == "" {
				return nil, nil, invalid
			}
			r.SetPathValue(parameter.Name, text(v))
		case "header":
			var value string
			// The SDK decodes JSON numbers as float64. HTTP Upload-Offset only
			// accepts decimal integers, never scientific notation.
			if n, ok := v.(float64); ok {
				value = strconv.FormatFloat(n, 'f', -1, 64)
			} else {
				value = fmt.Sprint(v)
			}
			if strings.ContainsAny(value, "\r\n\x00") {
				return nil, nil, invalid
			}
			r.Header.Set(parameter.Name, value)
		case "query":
			switch values := v.(type) {
			case []any:
				for _, item := range values {
					q.Add(parameter.Name, fmt.Sprint(item))
				}
			case []string:
				for _, item := range values {
					q.Add(parameter.Name, item)
				}
			default:
				q.Set(parameter.Name, fmt.Sprint(v))
			}
		default:
			return nil, nil, invalid
		}
	}
	if op.Name == "get_media_content" {
		first, last, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
		start, e1 := strconv.ParseInt(first, 10, 64)
		end, e2 := strconv.ParseInt(last, 10, 64)
		if !ok || e1 != nil || e2 != nil || start < 0 || end < start || end-start >= maxBinary {
			return nil, nil, invalid
		}
	}
	r.URL.RawQuery = q.Encode()
	return r, body, nil
}

const maxBinary = 512 << 10

type response struct {
	headers http.Header
	status  int
	limit   int
	body    bytes.Buffer
}

func (w *response) Header() http.Header  { return w.headers }
func (w *response) WriteHeader(code int) { w.status = code }
func (w *response) Write(data []byte) (int, error) {
	if w.body.Len()+len(data) > w.limit {
		w.status = 413
		return 0, tooLarge
	}
	return w.body.Write(data)
}
func (op *operation) execute(r *http.Request) (json.RawMessage, error) {
	w := &response{headers: http.Header{}, status: 200, limit: 900000}
	binary := op.Name == "head_media_content" || op.Name == "get_media_content" || op.Name == "get_media_thumbnail"
	if binary {
		w.limit = maxBinary
	}
	op.handler(w, r)
	if w.status < 200 || w.status >= 300 {
		return nil, StatusError(w.status)
	}
	if binary {
		if op.Name == "get_media_content" && w.status != http.StatusPartialContent {
			// ServeContent falls back to the entire object on stale If-Range.
			return nil, conflict
		}
		result := map[string]any{"etag": w.headers.Get("ETag"), "mediaType": w.headers.Get("Content-Type")}
		if value := w.headers.Get("Content-Length"); value != "" {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || op.Method == "GET" && n != int64(w.body.Len()) {
				return nil, errors.New("invalid media length")
			}
			result["length"] = n
		}
		if op.Method == "GET" {
			result["data"] = w.body.Bytes()
			if value := w.headers.Get("Content-Range"); value != "" {
				result["contentRange"] = value
			}
		}
		return json.Marshal(result)
	}
	if w.body.Len() == 0 {
		out := map[string]int64{}
		for header, key := range map[string]string{"Upload-Offset": "uploadOffset", "Upload-Length": "uploadLength"} {
			if value := w.headers.Get(header); value != "" {
				v, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					return nil, err
				}
				out[key] = v
			}
		}
		return json.Marshal(out)
	}
	if tag := w.headers.Get("ETag"); tag != "" {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(w.body.Bytes(), &object); err != nil {
			return nil, err
		}
		object["etag"], _ = json.Marshal(tag)
		return json.Marshal(object)
	}
	return w.body.Bytes(), nil
}
