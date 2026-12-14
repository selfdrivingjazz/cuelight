package operatorapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

var errUnusedPlacementCall = errors.New("unused placement repository call")

// grantRepository serves one grant and accepts posts against a fixed
// composition binding; persistence is covered by the store integration test.
type grantRepository struct{ grant placement.Grant }

func (r grantRepository) PostPlacement(_ context.Context, request placement.PostRequest, accept func(placement.Binding, placement.PostRequest) (placement.Accepted, error)) (protocol.Placement, error) {
	composition := canonical.CompositionPresentation{ID: "composition", Width: 100, Height: 100, Layers: []canonical.CompositionLayer{
		{ID: "ticker", Name: "Ticker", Width: 100, Height: 10, AllowPlacements: true, AllowedKinds: []canonical.CompositionContentKind{canonical.CompositionContentText}, MaxTTLSeconds: 600},
		{ID: "base", Name: "Base", Y: 10, Width: 100, Height: 90, AllowPlacements: true, AllowedKinds: []canonical.CompositionContentKind{canonical.CompositionContentText}, MaxTTLSeconds: 600},
	}}
	accepted, err := accept(placement.Binding{AssignmentID: "assignment", Composition: &composition}, request)
	if err != nil {
		return protocol.Placement{}, err
	}
	return protocol.Placement{ID: "placement", NodeID: request.NodeID, ZoneID: request.ZoneID, Content: accepted.Content, ExpiresAt: placement.FormatTime(accepted.ExpiresAt)}, nil
}
func (r grantRepository) PlacementGrant(_ context.Context, tokenID string) (placement.Grant, error) {
	if tokenID != r.grant.TokenID {
		return placement.Grant{}, placement.ErrTokenNotFound
	}
	return r.grant, nil
}
func (grantRepository) DeletePlacement(context.Context, placement.DeleteRequest) error {
	return errUnusedPlacementCall
}
func (grantRepository) NodeFeatures(context.Context, string) ([]string, bool, error) {
	return nil, false, nil
}
func (grantRepository) ClearPlacements(context.Context, placement.ClearRequest) error {
	return errUnusedPlacementCall
}
func (grantRepository) PlacementSnapshot(context.Context, string, time.Time) (protocol.PlacementSnapshot, error) {
	return protocol.PlacementSnapshot{}, errUnusedPlacementCall
}
func (grantRepository) PlacementRevision(context.Context, string) (int64, error) {
	return 0, errUnusedPlacementCall
}
func (grantRepository) CreatePlacementToken(context.Context, placement.Grant, func(context.Context, string) (auth.CreatedToken, error)) (auth.CreatedToken, placement.Grant, error) {
	return auth.CreatedToken{}, placement.Grant{}, errUnusedPlacementCall
}
func (grantRepository) ListPlacementTokens(context.Context, string) ([]placement.Grant, error) {
	return nil, errUnusedPlacementCall
}
func (grantRepository) RevokePlacementToken(context.Context, string, string, time.Time) error {
	return errUnusedPlacementCall
}

func TestPlacementTokenIsConfinedToItsGrant(t *testing.T) {
	expiresAt := time.Now().Add(10 * time.Second)
	grant := placement.Grant{TokenID: "token", NodeID: "node-a", ZoneIDs: []string{"ticker"},
		AllowedKinds: []canonical.CompositionContentKind{canonical.CompositionContentText}, MaxTTLSeconds: 30, ExpiresAt: expiresAt}
	handler := func(scopes []string, grant placement.Grant) http.Handler {
		return NewHandler(Dependencies{Auth: testAuth{scopes: scopes}, Placements: placement.Service{Repository: grantRepository{grant: grant}}})
	}
	agent := handler([]string{placement.Scope}, grant)
	post := func(h http.Handler, path, body string) int {
		t.Helper()
		return withHeader(h, http.MethodPost, path, "secret", strings.NewReader(body), map[string]string{"Idempotency-Key": "placement-key-0123456789"}).Code
	}
	text := `{"content":{"kind":"text","text":"Hello"},"ttlSeconds":30}`

	response := withHeader(agent, http.MethodPost, "/nodes/node-a/zones/ticker/placements", "secret", strings.NewReader(text), map[string]string{"Idempotency-Key": "placement-key-0123456789"})
	if response.Code != http.StatusCreated {
		t.Fatalf("granted post = %d %s", response.Code, response.Body.String())
	}
	var created protocol.Placement
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ExpiresAt != placement.FormatTime(expiresAt) {
		t.Fatalf("placement expiry %s must be capped at the token expiry %s", created.ExpiresAt, placement.FormatTime(expiresAt))
	}
	for name, attempt := range map[string]struct {
		path, body string
		want       int
	}{
		"other node":    {"/nodes/node-b/zones/ticker/placements", text, http.StatusForbidden},
		"other zone":    {"/nodes/node-a/zones/base/placements", text, http.StatusForbidden},
		"other kind":    {"/nodes/node-a/zones/ticker/placements", `{"content":{"kind":"web","url":"https://example.com"},"ttlSeconds":10}`, http.StatusForbidden},
		"ttl over cap":  {"/nodes/node-a/zones/ticker/placements", `{"content":{"kind":"text","text":"Hello"},"ttlSeconds":31}`, http.StatusBadRequest},
		"issue a token": {"/nodes/node-a/placement-tokens", `{"name":"x","zoneIds":["ticker"],"allowedKinds":["text"],"maxTtlSeconds":10,"expiresInSeconds":600}`, http.StatusForbidden},
	} {
		if got := post(agent, attempt.path, attempt.body); got != attempt.want {
			t.Errorf("%s: status %d, want %d", name, got, attempt.want)
		}
	}
	for _, path := range []string{"/nodes/node-a", "/nodes/node-a/assignment", "/compositions", "/operator/me", "/nodes/node-a/placement-tokens"} {
		if got := request(agent, http.MethodGet, path, "secret", nil).Code; got != http.StatusForbidden {
			t.Errorf("GET %s with a placement token = %d, want 403", path, got)
		}
	}
	if got := withHeader(agent, http.MethodDelete, "/nodes/node-a/placements", "secret", nil, map[string]string{"Idempotency-Key": "placement-key-0123456789"}).Code; got != http.StatusForbidden {
		t.Errorf("clear-all with a placement token = %d, want 403", got)
	}

	grant.ExpiresAt = time.Now().Add(-time.Second)
	if got := post(handler([]string{placement.Scope}, grant), "/nodes/node-a/zones/ticker/placements", text); got != http.StatusUnauthorized {
		t.Errorf("expired grant = %d, want 401", got)
	}
	if got := post(handler([]string{ScopeMediaWrite}, grant), "/nodes/node-a/zones/ticker/placements", text); got != http.StatusForbidden {
		t.Errorf("operator without assignment_write = %d, want 403", got)
	}
}
