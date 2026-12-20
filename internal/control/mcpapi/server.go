// Package mcpapi exposes the reviewed subset of the operator API over MCP.
package mcpapi

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
)

//go:generate go run ./generate
//go:embed manifest.json
var manifest []byte

type operation struct {
	Name, Role, Effect, Path, Method, Description string
	Scopes, ContentTypes                          []string
	ReadOnlyHint, DestructiveHint, IdempotentHint bool
	Kiosk                                         bool
	Parameters                                    map[string]struct{ In, Name string }
	InputSchema                                   json.RawMessage
	validate                                      *jsonschema.Resolved
	handler                                       http.HandlerFunc
}

func (o *operation) allowed(p principal) bool {
	if o.Name == "create_editor_link" && (p.grant == nil || p.grant.EditorService == "") {
		return false
	}
	if p.role == "kiosk" {
		if p.grant == nil || p.grant.KioskSubject == "" {
			return false
		}
		// Only a separate, program-pinned delegate can act on the kiosk's behalf.
		if p.grant.ProgramMediaID != "" {
			if o.Name != "import_media" && o.Name != "node_signal" && o.Name != "get_program_state" {
				return false
			}
		} else if !o.Kiosk {
			return false
		}
	}
	if o.Role == "organizer" && p.role != "organizer" {
		return false
	}
	if o.Name == "audit_events" {
		if p.grant == nil {
			return slices.Contains(p.actor.Scopes, auth.ScopeSecurityAdmin)
		}
		return slices.ContainsFunc(p.actor.Scopes, func(scope string) bool {
			return scope != "import" && scope != "node_signal" && scope != "program_state" && scope != "launch_program" && scope != "editor_mint"
		})
	}
	for _, scope := range o.Scopes {
		if scope == "import" && p.grant == nil {
			if !slices.Contains(p.actor.Scopes, "media_read") || !slices.Contains(p.actor.Scopes, "media_write") {
				return false
			}
			continue
		}
		if !slices.Contains(p.actor.Scopes, scope) {
			return false
		}
	}
	return true
}
func operations(deps Services) (map[string]*operation, error) {
	var ops map[string]*operation
	if err := json.Unmarshal(manifest, &ops); err != nil {
		return nil, err
	}
	handlers := operatorapi.MCPHandlers(deps.Operator)
	maps.Copy(handlers, media.MCPHandlers(deps.Media))
	maps.Copy(handlers, deps.adapters())
	for id, op := range ops {
		if op.Role != "member" && op.Role != "organizer" {
			delete(ops, id)
			continue
		}
		op.handler = handlers[id]
		if op.handler == nil || len(op.Scopes) == 0 {
			return nil, fmt.Errorf("missing binding for %s", id)
		}
		delete(handlers, id)
	}
	if len(handlers) > 0 {
		return nil, errors.New("unclassified MCP handler")
	}
	ops["listNodes"].Description = "List Cuelight screens by name. Follow page.nextCursor for more screens."
	if deps.EditorOrigin != "" {
		ops["createEditorLink"] = &operation{Name: "create_editor_link", Role: "member", Effect: "credential", Scopes: []string{"editor_mint"}, Description: "Create a 12-hour library link for the verified requester. Private delivery only.", InputSchema: json.RawMessage(`{"type":"object","properties":{"playlistId":{"type":"string","format":"uuid"}},"additionalProperties":false,"required":["playlistId"]}`)}
	}
	ops["nodeSignal"] = signalOperation(true)
	ops["getProgramState"] = signalOperation(false)
	ops["importMedia"] = &operation{Name: "import_media", Role: "member", Effect: "create", Scopes: []string{"import"}, Description: "Import a public HTTPS video (up to 900 seconds and 256 MiB) or embeddable page. Set frameOrigin to the embedding site's origin. A warning means the site blocked the import check.", InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","minLength":1,"maxLength":2048},"frameOrigin":{"type":"string","minLength":1,"maxLength":2048}},"additionalProperties":false,"required":["url"]}`)}
	ops["play"] = &operation{Name: "play", Role: "member", Effect: "replace", DestructiveHint: true, Scopes: []string{"node_read", "media_read", "media_write", "assignment_write", "import"}, Description: "Play a public HTTPS video or page on one Cuelight screen by exact name. A warning means the site blocked the import check. Only playing=true confirms playback.", InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","minLength":1,"maxLength":2048},"node":{"type":"string","minLength":1,"maxLength":200}},"additionalProperties":false,"required":["node","url"]}`)}
	ops["auditEvents"] = &operation{Name: "audit_events", Role: "organizer", Effect: "read", ReadOnlyHint: true, IdempotentHint: true, Description: "Review recent MCP activity, optionally for one resource.", InputSchema: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":100},"resourceId":{"type":"string","format":"uuid"}},"additionalProperties":false}`)}
	for id, op := range ops {
		var schema jsonschema.Schema
		if err := json.Unmarshal(op.InputSchema, &schema); err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		var err error
		op.validate, err = schema.Resolve(nil)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
	}
	return ops, nil
}

type service struct {
	ops          map[string]*operation
	grants       []grant
	auth         *auth.Service
	store        *store.Store
	replay       *auth.IdempotencyService
	version      string
	servers      sync.Map
	editorOrigin string
}

type principalKey struct{}

type Server struct {
	http.Handler
	Editor http.Handler
}

func New(version, config string, repository *store.Store, authn *auth.Service, deps Services) (*Server, error) {
	if err := validateEditorConfig(deps); err != nil {
		return nil, err
	}
	grants, err := parseGrants(config)
	if err != nil {
		return nil, err
	}
	deps.store = repository
	ops, err := operations(deps)
	if err != nil {
		return nil, err
	}
	s := &service{grants: grants, ops: ops, store: repository, auth: authn, replay: auth.NewIdempotencyService(repository, pki.SystemClock(), 24*time.Hour), version: version}
	s.editorOrigin = deps.EditorOrigin
	// For a loopback TLS tunnel only the administrator-pinned audience may use
	// its real DNS Host. All other requests retain the SDK's localhost checks.
	opts := &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 2 << 20, PropagateRequestCancellation: true}
	standard := mcp.NewStreamableHTTPHandler(s.catalog, opts)
	pinnedOpts := *opts
	pinnedOpts.DisableLocalhostProtection = true
	pinned := mcp.NewStreamableHTTPHandler(s.catalog, &pinnedOpts)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Origin") != "" {
			http.Error(w, "Origin not allowed", http.StatusForbidden)
			return
		}
		p, err := s.authenticate(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="Cuelight"`)
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
		if r.TLS != nil {
			for _, g := range grants {
				if p.grant != nil && p.grant.Audience != g.Audience {
					continue
				}
				u, _ := url.Parse(g.Audience)
				if strings.EqualFold(r.Host, u.Host) {
					pinned.ServeHTTP(w, r)
					return
				}
			}
		}
		standard.ServeHTTP(w, r)
	})
	return &Server{Handler: handler, Editor: s.editorHandler(deps.EditorIngress)}, nil
}
func (s *service) catalog(r *http.Request) *mcp.Server {
	p := r.Context().Value(principalKey{}).(principal)
	// Only the finite policy mask is cached, never credentials or actors.
	var mask uint64
	var i int
	for _, scope := range scopes {
		if slices.Contains(p.actor.Scopes, scope) {
			mask |= 1 << i
		}
		i++
	}
	if p.role == "organizer" {
		mask |= 1 << i
	}
	if p.grant != nil {
		mask |= 2 << i
	}
	if slices.Contains(p.actor.Scopes, auth.ScopeSecurityAdmin) {
		mask |= 4 << i
	}
	if v, ok := s.servers.Load(mask); ok {
		return v.(*mcp.Server)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "cuelight", Version: s.version}, &mcp.ServerOptions{PageSize: 24})
	for id, op := range s.ops {
		if !op.allowed(p) {
			continue
		}
		t := &mcp.Tool{Name: op.Name, Description: op.Description, Meta: mcp.Meta{"mcp/role": op.Role}, InputSchema: op.InputSchema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: op.ReadOnlyHint, DestructiveHint: &op.DestructiveHint, IdempotentHint: op.IdempotentHint}}
		if op.Kiosk {
			t.Meta["mcp/kiosk"] = true
		}
		srv.AddTool(t, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			principal := ctx.Value(principalKey{}).(principal)
			ctx, cancel := context.WithTimeout(principal.request, 245*time.Second)
			defer cancel()
			data, err := s.invoke(ctx, principal, id, op, req.Params.Arguments)
			msg := string(data)
			if err != nil {
				msg = message(err)
			}
			return &mcp.CallToolResult{IsError: err != nil, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil
		})
	}
	actual, _ := s.servers.LoadOrStore(mask, srv)
	return actual.(*mcp.Server)
}
func (s *service) invoke(ctx context.Context, p principal, id string, op *operation, raw json.RawMessage) (data json.RawMessage, err error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	p, err = s.requester(ctx, p, op.Name, raw)
	var args map[string]any
	if err == nil && json.Unmarshal(raw, &args) != nil {
		err = invalid
	}
	e := newEvent(p, op.Name, args)
	// Mutations record success in their own DB transaction. Refusals and
	// failures have a separate receipt, even if the request was cancelled.
	ownReceipt := op.handler != nil && !op.ReadOnlyHint || id == "nodeSignal" || id == "createEditorLink"
	defer func() {
		if err != nil || !ownReceipt && (!op.ReadOnlyHint || p.role == "kiosk") {
			if failure := s.receipt(ctx, e, err); failure != nil {
				err = failure
			}
		}
	}()
	if err != nil || !op.allowed(p) {
		return nil, denied
	}
	if op.validate.Validate(args) != nil {
		return nil, invalid
	}
	ctx = auth.WithActor(ctx, p.actor)
	// Projections must see the verified requester's role, not the transport
	// grant's ceiling from catalog discovery.
	ctx = context.WithValue(ctx, principalKey{}, p)
	switch id {
	case "createEditorLink":
		return s.mintEditor(ctx, p, e)
	case "nodeSignal", "getProgramState":
		return s.program(ctx, p, args, e, id == "nodeSignal", raw)
	case "auditEvents":
		if args["resourceId"] != nil && validID(args["resourceId"]) == "" {
			return nil, invalid
		}
		return s.history(ctx, p, args)
	case "importMedia", "play":
		data, err = s.runImport(ctx, p, id, args)
		if err == nil {
			var out struct {
				ID, MediaID        string
				Node               struct{ ID string }
				AssignedGeneration *int64
			}
			if json.Unmarshal(data, &out) != nil {
				return nil, invalid
			}
			e.Resource = validID(out.ID)
			if id == "play" {
				e.Node = validID(out.Node.ID)
				e.Resource = e.Node
				e.Target = validID(out.MediaID)
				e.Version = out.AssignedGeneration
			}
		}
		return data, err
	}
	return s.run(ctx, p, id, op, args, e)
}
