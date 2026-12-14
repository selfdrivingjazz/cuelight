// Package placement manages temporary zone placements on composition
// screens and the restricted placement tokens agents use to post them.
//
// A placement replaces one zone's visible content until its absolute expiry.
// Each node keeps at most one placement per zone: a newer accepted placement
// supersedes the previous one permanently. Placements are bound to the
// assignment current when they were accepted and end with it. Placement
// changes advance a node-local feed revision and never touch assignment
// generations or release digests.
package placement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/compositions"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

// Scope is the only scope a placement token carries. Operator routes refuse
// it; placement routes accept it only together with the token's grant.
const Scope = "placement_write"

// FeatureWebPlacements is the capability a node must advertise before it is
// sent web placements: its renderer isolates untrusted placement pages from
// privileged bridges. Older renderers still receive text and media.
const FeatureWebPlacements = "web-placements"

const (
	MaxTokenNameRunes     = 200
	MaxTokenZones         = 16
	MinTokenLifetime      = 60
	MaxTokenLifetime      = 90 * 24 * 60 * 60
	MaxFeedWait           = 30 * time.Second
	idempotencyRetention  = 24 * time.Hour
	defaultFeedPollPeriod = 250 * time.Millisecond
)

var (
	ErrNotFound = errors.New("placement not found")
	ErrInvalid  = errors.New("invalid placement request")
	// ErrNotComposition reports a screen whose current assignment is not a
	// composition (or that has no assignment).
	ErrNotComposition = errors.New("screen is not showing a composition")
	ErrZoneNotFound   = errors.New("zone not found in the screen's composition")
	// ErrRejected reports content the zone's operator policy refuses.
	ErrRejected            = errors.New("zone refuses this placement")
	ErrForbidden           = errors.New("placement token does not grant this")
	ErrTokenExpired        = errors.New("placement token has expired")
	ErrTokenNotFound       = errors.New("placement token not found")
	ErrIdempotencyConflict = errors.New("idempotency key was already used with a different request")
	// ErrUnsupportedContent reports web content for a screen whose latest
	// capability report does not include FeatureWebPlacements.
	ErrUnsupportedContent = errors.New(`screen does not support web placements (capability "web-placements" not reported)`)
)

// Grant restricts a placement token to one node, some zones, some content
// kinds, a maximum TTL, and an absolute expiry.
type Grant struct {
	TokenID       string
	NodeID        string
	Name          string
	ZoneIDs       []string
	AllowedKinds  []canonical.CompositionContentKind
	MaxTTLSeconds int
	CreatedBy     string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	RevokedAt     *time.Time
}

// Active reports whether the grant has not expired at now. Revocation is
// enforced by token authentication itself.
func (g Grant) Active(now time.Time) bool { return now.Before(g.ExpiresAt) }

// AllowsZone reports whether the grant covers zoneID.
func (g Grant) AllowsZone(zoneID string) bool { return slices.Contains(g.ZoneIDs, zoneID) }

// Principal is the authenticated caller of a placement route. A nil Grant is
// an operator holding the route's assignment scope.
type Principal struct {
	ActorID string
	TokenID string
	Grant   *Grant
}

// PostInput is the body of a placement POST.
type PostInput struct {
	Content    canonical.CompositionContent `json:"content"`
	TTLSeconds int                          `json:"ttlSeconds"`
}

// Binding is what a placement binds to: the node's current assignment and,
// when it is a composition release, its composition.
type Binding struct {
	AssignmentID string
	Composition  *canonical.CompositionPresentation
	Resolve      compositions.MediaResolver
	// Features are the renderer features of the node's latest capability
	// report, read under the same node lock as the placement mutation.
	Features []string
}

// Accepted is a placement ready to persist.
type Accepted struct {
	Content        canonical.CompositionContent
	ArtifactDigest string
	ExpiresAt      time.Time
}

// PostRequest is one placement POST after authentication. Repositories must,
// after taking the node lock, take acceptance time from Clock, re-read the
// principal's token (revocation, grant, expiry) and pass the refreshed
// request to accept.
type PostRequest struct {
	NodeID         string
	ZoneID         string
	Principal      Principal
	IdempotencyKey string
	RequestDigest  string
	Input          PostInput
	Now            time.Time
	Clock          func() time.Time
}

// DeleteRequest removes one placement by ID; it never clears a placement
// that superseded it. A token principal may only delete within its granted
// zones. Clock and principal refresh follow PostRequest.
type DeleteRequest struct {
	NodeID         string
	PlacementID    string
	Principal      Principal
	IdempotencyKey string
	RequestDigest  string
	Now            time.Time
	Clock          func() time.Time
}

// ClearRequest removes every placement on a node (operators only).
type ClearRequest struct {
	NodeID         string
	ActorID        string
	IdempotencyKey string
	RequestDigest  string
	Now            time.Time
}

// TokenInput is the body of a placement token request.
type TokenInput struct {
	Name             string   `json:"name"`
	ZoneIDs          []string `json:"zoneIds"`
	AllowedKinds     []string `json:"allowedKinds"`
	MaxTTLSeconds    int      `json:"maxTtlSeconds"`
	ExpiresInSeconds int      `json:"expiresInSeconds"`
}

// IssuedToken is returned once; Token is the only copy of the secret.
type IssuedToken struct {
	Token         string   `json:"token"`
	ID            string   `json:"id"`
	ExpiresAt     string   `json:"expiresAt"`
	NodeID        string   `json:"nodeId"`
	ZoneIDs       []string `json:"zoneIds"`
	AllowedKinds  []string `json:"allowedKinds"`
	MaxTTLSeconds int      `json:"maxTtlSeconds"`
}

// TokenInfo is the secret-free listing form of a placement token.
type TokenInfo struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	NodeID        string   `json:"nodeId"`
	ZoneIDs       []string `json:"zoneIds"`
	AllowedKinds  []string `json:"allowedKinds"`
	MaxTTLSeconds int      `json:"maxTtlSeconds"`
	ExpiresAt     string   `json:"expiresAt"`
	CreatedAt     string   `json:"createdAt"`
	CreatedBy     string   `json:"createdBy"`
	Revoked       bool     `json:"revoked"`
	RevokedAt     string   `json:"revokedAt,omitempty"`
}

// TokenIssuer creates the underlying admin token for actorID within ctx's
// transaction; auth.Service.Create satisfies it.
type TokenIssuer func(ctx context.Context, actorID string, scopes []string) (auth.CreatedToken, error)

// Repository persists placements and grants. Mutations run in one
// transaction holding the node lock, so binding, supersession, revision and
// idempotency record change together.
type Repository interface {
	// PostPlacement replays a recorded response for the idempotency key or
	// runs accept against the node's current binding and stores the result,
	// superseding the zone's previous placement.
	PostPlacement(ctx context.Context, request PostRequest, accept func(Binding, PostRequest) (Accepted, error)) (protocol.Placement, error)
	DeletePlacement(ctx context.Context, request DeleteRequest) error
	ClearPlacements(ctx context.Context, request ClearRequest) error
	// PlacementSnapshot lists unexpired placements bound to the node's
	// current assignment, with the node's revision.
	PlacementSnapshot(ctx context.Context, nodeID string, now time.Time) (protocol.PlacementSnapshot, error)
	PlacementRevision(ctx context.Context, nodeID string) (int64, error)
	CreatePlacementToken(ctx context.Context, grant Grant, issue func(ctx context.Context, actorID string) (auth.CreatedToken, error)) (auth.CreatedToken, Grant, error)
	PlacementGrant(ctx context.Context, tokenID string) (Grant, error)
	// NodeFeatures reads the node's latest reported renderer features.
	NodeFeatures(ctx context.Context, nodeID string) (features []string, found bool, err error)
	ListPlacementTokens(ctx context.Context, nodeID string) ([]Grant, error)
	RevokePlacementToken(ctx context.Context, nodeID, tokenID string, at time.Time) error
}

type Service struct {
	Repository Repository
	Issue      TokenIssuer
	Now        func() time.Time
	// PollPeriod bounds how often a waiting feed re-reads the revision.
	PollPeriod time.Duration
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Snapshot returns the node's current placements. A token principal sees
// only its granted zones.
func (s Service) Snapshot(ctx context.Context, nodeID string, principal Principal) (protocol.PlacementSnapshot, error) {
	snapshot, err := s.Repository.PlacementSnapshot(ctx, nodeID, s.now())
	if err != nil {
		return protocol.PlacementSnapshot{}, err
	}
	if principal.Grant != nil {
		snapshot.Placements = slices.DeleteFunc(snapshot.Placements, func(p protocol.Placement) bool { return !principal.Grant.AllowsZone(p.ZoneID) })
	}
	return snapshot, nil
}

// Feed is the node's long poll. An empty after returns at once; otherwise
// it waits until the revision differs from after or wait (capped at
// MaxFeedWait) elapses, then returns the current full snapshot, possibly
// unchanged.
func (s Service) Feed(ctx context.Context, nodeID, after string, wait time.Duration) (protocol.PlacementSnapshot, error) {
	if wait < 0 {
		return protocol.PlacementSnapshot{}, fmt.Errorf("%w: wait must not be negative", ErrInvalid)
	}
	wait = min(wait, MaxFeedWait)
	if after != "" && wait > 0 {
		previous, err := strconv.ParseInt(after, 10, 64)
		if err != nil || previous < 0 {
			return protocol.PlacementSnapshot{}, fmt.Errorf("%w: after must be a revision", ErrInvalid)
		}
		if err := s.waitForRevision(ctx, nodeID, previous, wait); err != nil {
			return protocol.PlacementSnapshot{}, err
		}
	}
	return s.Repository.PlacementSnapshot(ctx, nodeID, s.now())
}

func (s Service) waitForRevision(ctx context.Context, nodeID string, previous int64, wait time.Duration) error {
	period := s.PollPeriod
	if period <= 0 {
		period = defaultFeedPollPeriod
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		current, err := s.Repository.PlacementRevision(ctx, nodeID)
		if err != nil {
			return err
		}
		if current != previous {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-ticker.C:
		}
	}
}

// Post accepts a placement for zoneID on nodeID.
func (s Service) Post(ctx context.Context, nodeID, zoneID string, principal Principal, idempotencyKey string, input PostInput) (protocol.Placement, error) {
	if principal.ActorID == "" || idempotencyKey == "" {
		return protocol.Placement{}, fmt.Errorf("%w: actor and idempotency key are required", ErrInvalid)
	}
	if err := canonical.ValidateCompositionLayerID(zoneID); err != nil {
		return protocol.Placement{}, fmt.Errorf("%w: %v", ErrZoneNotFound, err)
	}
	digest, err := requestDigest("post", nodeID, zoneID, input)
	if err != nil {
		return protocol.Placement{}, err
	}
	request := PostRequest{NodeID: nodeID, ZoneID: zoneID, Principal: principal, IdempotencyKey: idempotencyKey, RequestDigest: digest, Input: input, Now: s.now(), Clock: s.now}
	return s.Repository.PostPlacement(ctx, request, Accept)
}

// Accept applies a binding, the zone's operator policy and the caller's
// grant to a placement request. It is pure apart from media resolution.
func Accept(binding Binding, request PostRequest) (Accepted, error) {
	if binding.AssignmentID == "" || binding.Composition == nil {
		return Accepted{}, ErrNotComposition
	}
	layer, ok := binding.Composition.Layer(request.ZoneID)
	if !ok {
		return Accepted{}, fmt.Errorf("%w: %q", ErrZoneNotFound, request.ZoneID)
	}
	content := request.Input.Content
	ttl := request.Input.TTLSeconds
	if grant := request.Principal.Grant; grant != nil {
		switch {
		case grant.NodeID != request.NodeID, !grant.AllowsZone(request.ZoneID):
			return Accepted{}, fmt.Errorf("%w: zone %q", ErrForbidden, request.ZoneID)
		case !slices.Contains(grant.AllowedKinds, content.Kind):
			return Accepted{}, fmt.Errorf("%w: %q content", ErrForbidden, content.Kind)
		case !grant.Active(request.Now):
			return Accepted{}, ErrTokenExpired
		case ttl < 1 || ttl > grant.MaxTTLSeconds:
			return Accepted{}, fmt.Errorf("%w: ttlSeconds must be between 1 and %d for this token", ErrRejected, grant.MaxTTLSeconds)
		}
	}
	if err := canonical.ValidateCompositionPlacement(layer, content, ttl); err != nil {
		return Accepted{}, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	// Device security gate, independent of zone policy: untrusted web pages
	// are only sent to renderers that isolate them.
	if content.Kind == canonical.CompositionContentWeb && !slices.Contains(binding.Features, FeatureWebPlacements) {
		return Accepted{}, ErrUnsupportedContent
	}
	resolved, artifact, err := compositions.ResolveContent(content, binding.Resolve)
	if err != nil {
		if errors.Is(err, compositions.ErrMediaUnavailable) || errors.Is(err, compositions.ErrInvalid) {
			return Accepted{}, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		return Accepted{}, err
	}
	accepted := Accepted{Content: resolved, ExpiresAt: request.Now.Add(time.Duration(ttl) * time.Second).UTC().Truncate(time.Millisecond)}
	if grant := request.Principal.Grant; grant != nil && grant.ExpiresAt.Before(accepted.ExpiresAt) {
		// A placement never outlives the credential that posted it.
		accepted.ExpiresAt = grant.ExpiresAt.UTC()
	}
	if artifact != nil {
		accepted.ArtifactDigest = artifact.Digest
	}
	return accepted, nil
}

// Delete removes one placement. Token principals may only delete placements
// in their granted zones.
func (s Service) Delete(ctx context.Context, nodeID, placementID string, principal Principal, idempotencyKey string) error {
	if principal.ActorID == "" || idempotencyKey == "" {
		return fmt.Errorf("%w: actor and idempotency key are required", ErrInvalid)
	}
	digest, err := requestDigest("delete", nodeID, placementID, nil)
	if err != nil {
		return err
	}
	return s.Repository.DeletePlacement(ctx, DeleteRequest{NodeID: nodeID, PlacementID: placementID, Principal: principal, IdempotencyKey: idempotencyKey, RequestDigest: digest, Now: s.now(), Clock: s.now})
}

// Clear removes every placement on the node.
func (s Service) Clear(ctx context.Context, nodeID, actorID, idempotencyKey string) error {
	if actorID == "" || idempotencyKey == "" {
		return fmt.Errorf("%w: actor and idempotency key are required", ErrInvalid)
	}
	digest, err := requestDigest("clear", nodeID, "", nil)
	if err != nil {
		return err
	}
	return s.Repository.ClearPlacements(ctx, ClearRequest{NodeID: nodeID, ActorID: actorID, IdempotencyKey: idempotencyKey, RequestDigest: digest, Now: s.now()})
}

// Principal resolves a token actor's grant for nodeID. Expired grants and
// grants for other nodes are refused.
func (s Service) Principal(ctx context.Context, actor auth.Actor, nodeID string) (Principal, error) {
	if actor.TokenID == "" || !slices.Contains(actor.Scopes, Scope) {
		return Principal{}, ErrForbidden
	}
	grant, err := s.Repository.PlacementGrant(ctx, actor.TokenID)
	if err != nil {
		if errors.Is(err, ErrTokenNotFound) {
			return Principal{}, ErrForbidden
		}
		return Principal{}, err
	}
	if grant.NodeID != nodeID {
		return Principal{}, fmt.Errorf("%w: another screen", ErrForbidden)
	}
	if !grant.Active(s.now()) {
		return Principal{}, ErrTokenExpired
	}
	return Principal{ActorID: actor.ID, TokenID: actor.TokenID, Grant: &grant}, nil
}

// IssueToken creates a placement token for nodeID on behalf of actorID.
func (s Service) IssueToken(ctx context.Context, actorID, nodeID string, input TokenInput) (IssuedToken, error) {
	if s.Issue == nil {
		return IssuedToken{}, errors.New("placement token issuer is not configured")
	}
	grant, err := normalizeToken(input)
	if err != nil {
		return IssuedToken{}, err
	}
	if slices.Contains(grant.AllowedKinds, canonical.CompositionContentWeb) {
		features, _, err := s.Repository.NodeFeatures(ctx, nodeID)
		if err != nil {
			return IssuedToken{}, err
		}
		if !slices.Contains(features, FeatureWebPlacements) {
			return IssuedToken{}, ErrUnsupportedContent
		}
	}
	now := s.now()
	grant.NodeID, grant.CreatedBy = nodeID, actorID
	grant.CreatedAt = now.Truncate(time.Millisecond)
	grant.ExpiresAt = grant.CreatedAt.Add(time.Duration(input.ExpiresInSeconds) * time.Second)
	created, stored, err := s.Repository.CreatePlacementToken(ctx, grant, func(ctx context.Context, tokenActorID string) (auth.CreatedToken, error) {
		return s.Issue(ctx, tokenActorID, []string{Scope})
	})
	if err != nil {
		return IssuedToken{}, err
	}
	info := tokenInfo(stored)
	return IssuedToken{Token: created.Secret, ID: created.ID, ExpiresAt: info.ExpiresAt, NodeID: info.NodeID, ZoneIDs: info.ZoneIDs, AllowedKinds: info.AllowedKinds, MaxTTLSeconds: info.MaxTTLSeconds}, nil
}

// ListTokens lists a node's placement tokens without secrets.
func (s Service) ListTokens(ctx context.Context, nodeID string) ([]TokenInfo, error) {
	grants, err := s.Repository.ListPlacementTokens(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	items := make([]TokenInfo, len(grants))
	for index, grant := range grants {
		items[index] = tokenInfo(grant)
	}
	return items, nil
}

// RevokeToken revokes a node's placement token; repeating it is harmless.
func (s Service) RevokeToken(ctx context.Context, nodeID, tokenID string) error {
	return s.Repository.RevokePlacementToken(ctx, nodeID, tokenID, s.now())
}

func normalizeToken(input TokenInput) (Grant, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > MaxTokenNameRunes || strings.ContainsFunc(name, unicode.IsControl) {
		return Grant{}, fmt.Errorf("%w: name must be 1-%d characters without control characters", ErrInvalid, MaxTokenNameRunes)
	}
	if len(input.ZoneIDs) == 0 || len(input.ZoneIDs) > MaxTokenZones {
		return Grant{}, fmt.Errorf("%w: zoneIds must list 1-%d zones", ErrInvalid, MaxTokenZones)
	}
	zones := slices.Clone(input.ZoneIDs)
	for _, zone := range zones {
		if err := canonical.ValidateCompositionLayerID(zone); err != nil {
			return Grant{}, fmt.Errorf("%w: zone %q: %v", ErrInvalid, zone, err)
		}
	}
	slices.Sort(zones)
	if len(slices.Compact(slices.Clone(zones))) != len(zones) {
		return Grant{}, fmt.Errorf("%w: zoneIds must be unique", ErrInvalid)
	}
	if len(input.AllowedKinds) == 0 {
		return Grant{}, fmt.Errorf("%w: allowedKinds must not be empty", ErrInvalid)
	}
	kinds := make([]canonical.CompositionContentKind, 0, len(input.AllowedKinds))
	for _, raw := range input.AllowedKinds {
		kind := canonical.CompositionContentKind(raw)
		if !canonical.ValidCompositionContentKind(kind) {
			return Grant{}, fmt.Errorf("%w: unknown content kind %q", ErrInvalid, raw)
		}
		if slices.Contains(kinds, kind) {
			return Grant{}, fmt.Errorf("%w: allowedKinds must be unique", ErrInvalid)
		}
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	if input.MaxTTLSeconds < 1 || input.MaxTTLSeconds > canonical.CompositionMaxPlacementTTL {
		return Grant{}, fmt.Errorf("%w: maxTtlSeconds must be between 1 and %d", ErrInvalid, canonical.CompositionMaxPlacementTTL)
	}
	if input.ExpiresInSeconds < MinTokenLifetime || input.ExpiresInSeconds > MaxTokenLifetime {
		return Grant{}, fmt.Errorf("%w: expiresInSeconds must be between %d and %d", ErrInvalid, MinTokenLifetime, MaxTokenLifetime)
	}
	return Grant{Name: name, ZoneIDs: zones, AllowedKinds: kinds, MaxTTLSeconds: input.MaxTTLSeconds}, nil
}

func tokenInfo(grant Grant) TokenInfo {
	kinds := make([]string, len(grant.AllowedKinds))
	for index, kind := range grant.AllowedKinds {
		kinds[index] = string(kind)
	}
	info := TokenInfo{
		ID: grant.TokenID, Name: grant.Name, NodeID: grant.NodeID, ZoneIDs: slices.Clone(grant.ZoneIDs), AllowedKinds: kinds,
		MaxTTLSeconds: grant.MaxTTLSeconds, ExpiresAt: FormatTime(grant.ExpiresAt), CreatedAt: FormatTime(grant.CreatedAt),
		CreatedBy: grant.CreatedBy, Revoked: grant.RevokedAt != nil,
	}
	if grant.RevokedAt != nil {
		info.RevokedAt = FormatTime(*grant.RevokedAt)
	}
	return info
}

// FormatTime is the wire form of placement times: RFC 3339 UTC with
// millisecond precision.
func FormatTime(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func requestDigest(operation, nodeID, target string, body any) (string, error) {
	encoded, err := json.Marshal(struct {
		Operation string `json:"operation"`
		NodeID    string `json:"nodeId"`
		Target    string `json:"target"`
		Body      any    `json:"body"`
	}{operation, nodeID, target, body})
	if err != nil {
		return "", fmt.Errorf("encode placement request: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// IdempotencyRetention is how long placement replay records are kept.
func IdempotencyRetention() time.Duration { return idempotencyRetention }
