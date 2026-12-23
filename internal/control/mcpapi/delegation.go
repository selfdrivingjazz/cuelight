package mcpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
)

var denied = errors.New("Permission denied.")
var invalid = errors.New("Invalid tool arguments.")
var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var via = regexp.MustCompile(`^(oauth|eval|member-agent|service:[a-zA-Z0-9_-]{1,64})$`)
var kioskSubject = regexp.MustCompile(`^kiosk:[a-z0-9][a-z0-9-]{0,63}$`)
var scopes = []string{"node_read", "node_write", "assignment_read", "assignment_write", "media_read", "media_write", "release_read", "import", "node_signal", "program_state", "launch_program", "editor_mint"}
var discordSubject = regexp.MustCompile(`^[0-9]{17,20}$`)

type grant struct {
	TokenSHA256, PublicKey, Issuer, Audience, Role string
	Scopes                                         []string
	EditorService                                  string   `json:"editorService,omitempty"`
	PageService                                    string   `json:"pageService,omitempty"`
	PagePrefix                                     string   `json:"pagePrefix,omitempty"`
	KioskSubject                                   string   `json:"kioskSubject,omitempty"`
	ProgramMediaID                                 string   `json:"programMediaId,omitempty"`
	NodeIDs                                        []string `json:"nodeIds,omitempty"`
	SignalTypes                                    []string `json:"signalTypes,omitempty"`
	key                                            ed25519.PublicKey
}

func parseGrants(raw string) ([]grant, error) {
	if raw == "" {
		return nil, nil
	}
	bad := errors.New("invalid CUELIGHT_CONTROL_MCP_GRANTS")
	var grants []grant
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if !json.Valid([]byte(raw)) || dec.Decode(&grants) != nil || len(grants) == 0 {
		return nil, bad
	}
	for i := range grants {
		g := &grants[i]
		u, err := url.Parse(g.Audience)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "/mcp" || u.RawQuery != "" || u.Fragment != "" || g.Issuer == "" || len(g.Issuer) > 512 || len(g.Scopes) == 0 || g.Role != "member" && g.Role != "organizer" {
			return nil, bad
		}
		digest, err := hex.DecodeString(g.TokenSHA256)
		if err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != g.TokenSHA256 {
			return nil, bad
		}
		der, err := base64.RawURLEncoding.DecodeString(g.PublicKey)
		if err != nil {
			return nil, bad
		}
		key, err := x509.ParsePKIXPublicKey(der)
		if err != nil {
			return nil, bad
		}
		pub, ok := key.(ed25519.PublicKey)
		if !ok {
			return nil, bad
		}
		g.key = pub
		if slices.Contains(g.Scopes, "editor_mint") != (g.EditorService != "") ||
			g.EditorService != "" && (!strings.HasPrefix(g.EditorService, "service:") || !via.MatchString(g.EditorService)) {
			return nil, bad
		}
		if g.PagePrefix != "" || g.PageService != "" {
			u, err := url.Parse(g.PagePrefix)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || strings.HasSuffix(u.Hostname(), ".") ||
				!pagePrefix.MatchString(g.PagePrefix) || !strings.HasPrefix(g.PageService, "service:") ||
				!via.MatchString(g.PageService) || !slices.Contains(g.Scopes, "media_write") {
				return nil, bad
			}
		}
		send := slices.Contains(g.Scopes, "node_signal")
		program := send || slices.Contains(g.Scopes, "program_state")
		if g.KioskSubject != "" && (!kioskSubject.MatchString(g.KioskSubject) ||
			!program && !slices.Contains(g.Scopes, "node_read") ||
			program && slices.Contains(g.Scopes, "node_read")) {
			return nil, bad
		}
		if program != (g.ProgramMediaID != "") || program != (len(g.NodeIDs) != 0) ||
			program && !uuid.MatchString(g.ProgramMediaID) || send != (len(g.SignalTypes) != 0) ||
			!send && slices.Contains(g.Scopes, "launch_program") {
			return nil, bad
		}
		g.ProgramMediaID = strings.ToLower(g.ProgramMediaID)
		for j, node := range g.NodeIDs {
			if !uuid.MatchString(node) && !(node == "*" && len(g.NodeIDs) == 1) {
				return nil, bad
			}
			g.NodeIDs[j] = strings.ToLower(node)
		}
		for _, kind := range g.SignalTypes {
			if !signals.Type.MatchString(kind) {
				return nil, bad
			}
		}
		for _, other := range grants[:i] {
			if other.TokenSHA256 == g.TokenSHA256 {
				return nil, bad
			}
		}
		for _, s := range g.Scopes {
			if !slices.Contains(scopes, s) {
				return nil, bad
			}
		}
	}
	return grants, nil
}

type principal struct {
	actor                     auth.Actor
	grant                     *grant
	signature                 string
	role, origin, correlation string
	request                   context.Context
}

func (p principal) delegated() bool {
	return p.grant != nil || p.origin == auth.ScopeLibraryEdit
}

func (s *service) authenticate(r *http.Request) (principal, error) {
	p := principal{request: r.Context()}
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(r.Header.Values("Authorization")) != 1 || len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return p, denied
	}
	token := fields[1]
	sig := r.Header.Values("X-MCP-Delegation")
	if len(sig) > 1 {
		return p, denied
	}
	if strings.HasPrefix(token, auth.SecretPrefix) {
		if len(sig) != 0 {
			return p, denied
		}
		a, err := s.auth.Authenticate(r.Context(), token)
		if err != nil || slices.Contains(a.Scopes, placement.Scope) {
			return p, denied
		}
		p.actor = a
		p.role = "organizer"
		p.origin = "operator"
		return p, nil
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	for i := range s.grants {
		g := &s.grants[i]
		if subtle.ConstantTimeCompare([]byte(digest), []byte(g.TokenSHA256)) == 1 {
			p.grant = g
			p.actor.Scopes = g.Scopes
			p.role = g.Role
			p.signature = r.Header.Get("X-MCP-Delegation")
			return p, nil
		}
	}
	return p, denied
}

type claims struct {
	Type, Iss, Aud, Sub, Name, Via, Role, JTI, Op, Hash string
	Iat, Exp                                            int64
}

func (s *service) requester(ctx context.Context, p principal, op string, args json.RawMessage) (principal, error) {
	if p.grant == nil {
		p.correlation = randomID()
		return p, nil
	}
	g := p.grant
	encoded, signature, ok := strings.Cut(p.signature, ".")
	if !ok || len(encoded) > 8192 {
		return principal{}, denied
	}
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || !ed25519.Verify(g.key, []byte(encoded), sig) {
		return principal{}, denied
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return principal{}, denied
	}
	var c claims
	now := time.Now().Unix()
	if json.Unmarshal(data, &c) != nil || c.Type != "mcp-delegation-v1" || c.Iss != g.Issuer || c.Aud != g.Audience || c.Op != op || c.Hash != fmt.Sprintf("%x", sha256.Sum256(args)) ||
		c.Iat < now-60 || c.Iat > now+5 || c.Exp <= now || c.Exp <= c.Iat || c.Exp > c.Iat+60 || !uuid.MatchString(c.JTI) ||
		strings.TrimSpace(c.Sub) == "" || len(c.Sub) > 1024 || strings.TrimSpace(c.Name) == "" || len(c.Name) > 512 || !via.MatchString(c.Via) {
		return principal{}, denied
	}
	if c.Role == "kiosk" {
		if c.Sub != g.KioskSubject || !strings.HasPrefix(c.Via, "service:") {
			return principal{}, denied
		}
		p.role = "kiosk"
	} else if strings.HasPrefix(c.Sub, "kiosk:") || c.Role != "member" && c.Role != "organizer" {
		return principal{}, denied
	}
	if op == "create_editor_link" && (c.Via != g.EditorService || !discordSubject.MatchString(c.Sub) || c.Role == "kiosk") {
		return principal{}, denied
	}
	id, err := s.store.DelegateMCP(ctx, c.Iss, c.Sub, c.Name, c.JTI, time.Unix(c.Exp, 0))
	if err != nil {
		return principal{}, denied
	}
	p.actor.ID = id
	p.origin = c.Via
	p.correlation = c.JTI
	if c.Role == "member" {
		p.role = "member"
	}
	return p, nil
}
