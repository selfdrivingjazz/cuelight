package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/compositions"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

type placementTestClock struct{}

func (placementTestClock) Now() time.Time { return time.Now().UTC() }

// TestPostgresCompositionPlacements covers the persistence and security
// invariants of compositions and placements end to end: publication and
// artifact closure, atomic zone replacement, delete-by-ID never removing a
// successor, assignment binding, expiry, replay, grant restrictions, and that
// placements never touch assignment generations or release digests.
func TestPostgresCompositionPlacements(t *testing.T) {
	repository, db := newPostgresTestStore(t)
	ctx := context.Background()
	actorID := "00000000-0000-4000-8000-000000000401"
	nodeID := "00000000-0000-4000-8000-000000000402"
	otherNodeID := "00000000-0000-4000-8000-000000000403"
	logoAsset, clipAsset := "00000000-0000-4000-8000-000000000404", "00000000-0000-4000-8000-000000000405"
	logoMedia, clipMedia := "00000000-0000-4000-8000-000000000406", "00000000-0000-4000-8000-000000000407"
	logoDigest, clipDigest := fmt.Sprintf("%064x", 41), fmt.Sprintf("%064x", 42)
	if err := repository.EnsureActor(ctx, actorID, "operator"); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO nodes (id, name, credential_state, event_epoch) VALUES ($1, 'screen', 'active', $1)`, []any{nodeID}},
		{`INSERT INTO nodes (id, name, credential_state, event_epoch) VALUES ($1, 'other', 'active', $1)`, []any{otherNodeID}},
		{`INSERT INTO artifacts (digest, size_bytes, media_type, state) VALUES ($1, 4, 'image/png', 'ready')`, []any{logoDigest}},
		{`INSERT INTO artifacts (digest, size_bytes, media_type, state) VALUES ($1, 8, 'video/mp4', 'ready')`, []any{clipDigest}},
		{`INSERT INTO assets (id, name) VALUES ($1, 'logo'), ($2, 'clip')`, []any{logoAsset, clipAsset}},
		{`INSERT INTO asset_artifacts (asset_id, artifact_digest, role) VALUES ($1, $2, 'original'), ($3, $4, 'original')`, []any{logoAsset, logoDigest, clipAsset, clipDigest}},
		{`INSERT INTO media (id, asset_id, title, created_by, updated_by) VALUES ($1, $2, 'Logo', $3, $3)`, []any{logoMedia, logoAsset, actorID}},
		{`INSERT INTO media (id, asset_id, title, created_by, updated_by) VALUES ($1, $2, 'Clip', $3, $3)`, []any{clipMedia, clipAsset, actorID}},
	} {
		if _, err := db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}

	// A media layer must name a file media item that exists.
	if _, err := repository.CreateComposition(ctx, compositions.Mutation{ActorID: actorID, IdempotencyKey: "composition-bad-0001"}, compositions.Input{
		Name: "Broken", Width: 1920, Height: 1080,
		Layers: []canonical.CompositionLayer{{ID: "logo", Name: "Logo", Width: 10, Height: 10, Content: &canonical.CompositionContent{Kind: canonical.CompositionContentMedia, MediaID: "00000000-0000-4000-8000-0000000004ff"}}},
	}); !errors.Is(err, compositions.ErrMediaUnavailable) {
		t.Fatalf("unknown media layer error = %v", err)
	}
	input := compositions.Input{
		Name: "Lobby", Width: 1920, Height: 1080,
		Layers: []canonical.CompositionLayer{
			{ID: "base", Name: "Base", Width: 1920, Height: 1080, Content: &canonical.CompositionContent{Kind: canonical.CompositionContentWeb, URL: "https://example.com/stream"}},
			{ID: "ticker", Name: "Ticker", Y: 980, Width: 1920, Height: 100, ZIndex: 2, AllowPlacements: true,
				AllowedKinds: []canonical.CompositionContentKind{canonical.CompositionContentText, canonical.CompositionContentMedia}, MaxTTLSeconds: 600},
			{ID: "logo", Name: "Logo", X: 1700, Width: 200, Height: 200, ZIndex: 1, Content: &canonical.CompositionContent{Kind: canonical.CompositionContentMedia, MediaID: logoMedia}},
			{ID: "side", Name: "Side", Width: 400, Height: 400, ZIndex: 3, AllowPlacements: true,
				AllowedKinds: []canonical.CompositionContentKind{canonical.CompositionContentWeb}, MaxTTLSeconds: 60},
		},
	}
	created, err := repository.CreateComposition(ctx, compositions.Mutation{ActorID: actorID, IdempotencyKey: "composition-create-0001"}, input)
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := repository.CreateComposition(ctx, compositions.Mutation{ActorID: actorID, IdempotencyKey: "composition-create-0001"}, input); err != nil || replay.ID != created.ID {
		t.Fatalf("create replay = %#v, %v", replay, err)
	}
	if created.Layers[2].Content.ArtifactDigest != "" {
		t.Fatalf("stored definitions keep authored media only: %#v", created.Layers[2].Content)
	}

	publisher := targetTestPublisher(t, repository)
	publisher.Compositions = repository
	assigner := assignment.Service{Assignments: repository, Releases: publisher, Features: repository}
	assign := func(key string, expected int64) assignment.Assignment {
		t.Helper()
		result, err := assigner.AssignTarget(ctx, assignment.Mutation{ActorID: actorID, IdempotencyKey: key}, nodeID, assignment.Target{CompositionID: created.ID, ExpectedGeneration: &expected})
		if err != nil {
			t.Fatal(err)
		}
		return result.Assignment
	}
	first := assign("assign-composition-0001", 0)
	envelope, err := repository.LoadRelease(ctx, first.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	presentation, ok := envelope.Payload.CompositionPlayback()
	if !ok || first.CompositionID != created.ID || presentation.ID != created.ID || len(envelope.Payload.Artifacts) != 1 || envelope.Payload.Artifacts[0].Digest != logoDigest ||
		!slices.Contains(envelope.Payload.RequiredFeatures, canonical.FeatureComposition) {
		t.Fatalf("composition release = %#v", envelope.Payload)
	}
	if logo, _ := presentation.Layer("logo"); logo.Content == nil || logo.Content.ArtifactDigest != logoDigest || logo.Content.MediaType != "image/png" {
		t.Fatalf("published logo layer = %#v", logo)
	}
	if allowed, err := repository.AuthorizeArtifact(ctx, nodeID, logoDigest); err != nil || !allowed {
		t.Fatalf("static layer artifact authorization = %v, %v", allowed, err)
	}
	if err := repository.PutCapabilities(ctx, otherNodeID, client.CapabilityReport{Platform: "linux", Architecture: "arm64", ProtocolVersion: canonical.ProtocolV1, RendererVersion: "1", ProfileID: "appliance", Features: []string{"mpv"}}); err != nil {
		t.Fatal(err)
	}
	other := int64(0)
	if _, err := assigner.AssignTarget(ctx, assignment.Mutation{ActorID: actorID, IdempotencyKey: "assign-minimal-0001"}, otherNodeID, assignment.Target{CompositionID: created.ID, ExpectedGeneration: &other}); !errors.Is(err, assignment.ErrUnsupportedTarget) {
		t.Fatalf("composition on a node without the feature = %v", err)
	}
	if err := repository.DeleteComposition(ctx, compositions.Mutation{ActorID: actorID}, created.ID); !errors.Is(err, compositions.ErrInUse) {
		t.Fatalf("deleting an assigned composition = %v", err)
	}

	authService := auth.NewService(repository, placementTestClock{}, rand.Reader)
	service := placement.Service{Repository: repository, Issue: authService.Create}
	operator := placement.Principal{ActorID: actorID}
	text := placement.PostInput{Content: canonical.CompositionContent{Kind: canonical.CompositionContentText, Text: "Doors open at 7"}, TTLSeconds: 60}
	revision := func() int64 {
		t.Helper()
		value, err := repository.PlacementRevision(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	generation := func() (int64, string) {
		t.Helper()
		var desired int64
		var digest string
		if err := db.QueryRowContext(ctx, `SELECT n.desired_generation, a.release_digest FROM nodes n
			JOIN assignments a ON a.node_id = n.id AND a.desired_generation = n.desired_generation WHERE n.id = $1`, nodeID).Scan(&desired, &digest); err != nil {
			t.Fatal(err)
		}
		return desired, digest
	}
	startRevision := revision()
	firstPlacement, err := service.Post(ctx, nodeID, "ticker", operator, "placement-post-0001", text)
	if err != nil {
		t.Fatal(err)
	}
	if firstPlacement.AssignmentID != first.ID || revision() != startRevision+1 {
		t.Fatalf("placement binding = %#v revision %d", firstPlacement, revision())
	}
	if replay, err := service.Post(ctx, nodeID, "ticker", operator, "placement-post-0001", text); err != nil || replay.ID != firstPlacement.ID || revision() != startRevision+1 {
		t.Fatalf("placement replay = %#v, %v", replay, err)
	}
	if _, err := service.Post(ctx, nodeID, "ticker", operator, "placement-post-0001", placement.PostInput{Content: text.Content, TTLSeconds: 61}); !errors.Is(err, placement.ErrIdempotencyConflict) {
		t.Fatalf("reused key with another body = %v", err)
	}
	clip := placement.PostInput{Content: canonical.CompositionContent{Kind: canonical.CompositionContentMedia, MediaID: clipMedia}, TTLSeconds: 120}
	successor, err := service.Post(ctx, nodeID, "ticker", operator, "placement-post-0002", clip)
	if err != nil {
		t.Fatal(err)
	}
	if successor.Content.ArtifactDigest != clipDigest || successor.Content.MediaType != "video/mp4" {
		t.Fatalf("media placement content = %#v", successor.Content)
	}
	snapshot, err := service.Snapshot(ctx, nodeID, operator)
	if err != nil || len(snapshot.Placements) != 1 || snapshot.Placements[0].ID != successor.ID || snapshot.AssignmentID != first.ID {
		t.Fatalf("snapshot after supersede = %#v, %v", snapshot, err)
	}
	if err := service.Delete(ctx, nodeID, firstPlacement.ID, operator, "placement-delete-0001"); !errors.Is(err, placement.ErrNotFound) {
		t.Fatalf("deleting a superseded placement = %v", err)
	}
	if snapshot, _ := service.Snapshot(ctx, nodeID, operator); len(snapshot.Placements) != 1 || snapshot.Placements[0].ID != successor.ID {
		t.Fatalf("delete of predecessor removed successor: %#v", snapshot)
	}
	if allowed, err := repository.AuthorizeArtifact(ctx, nodeID, clipDigest); err != nil || !allowed {
		t.Fatalf("active placement artifact authorization = %v, %v", allowed, err)
	}
	if allowed, err := repository.AuthorizeArtifact(ctx, otherNodeID, clipDigest); err != nil || allowed {
		t.Fatalf("placement artifact authorized for another node = %v, %v", allowed, err)
	}
	if later, err := repository.PlacementSnapshot(ctx, nodeID, time.Now().Add(time.Hour)); err != nil || len(later.Placements) != 0 {
		t.Fatalf("expired placements must be filtered: %#v, %v", later, err)
	}
	for name, attempt := range map[string]struct {
		zone  string
		input placement.PostInput
		want  error
	}{
		"closed zone":   {"base", text, placement.ErrRejected},
		"unknown zone":  {"missing", text, placement.ErrZoneNotFound},
		"ttl over zone": {"ticker", placement.PostInput{Content: text.Content, TTLSeconds: 601}, placement.ErrRejected},
		"web not kind":  {"ticker", placement.PostInput{Content: canonical.CompositionContent{Kind: canonical.CompositionContentWeb, URL: "https://example.com"}, TTLSeconds: 10}, placement.ErrRejected},
	} {
		if _, err := service.Post(ctx, nodeID, attempt.zone, operator, "placement-reject-"+name, attempt.input); !errors.Is(err, attempt.want) {
			t.Fatalf("%s: error = %v, want %v", name, err, attempt.want)
		}
	}

	// Web placements are a device security gate independent of zone policy:
	// refused until the node reports the web-placements capability.
	page := placement.PostInput{Content: canonical.CompositionContent{Kind: canonical.CompositionContentWeb, URL: "https://example.com/page"}, TTLSeconds: 60}
	if _, err := service.Post(ctx, nodeID, "side", operator, "placement-web-0001", page); !errors.Is(err, placement.ErrUnsupportedContent) {
		t.Fatalf("web placement before web-placements capability = %v", err)
	}
	if _, err := service.IssueToken(ctx, actorID, nodeID, placement.TokenInput{Name: "Web agent", ZoneIDs: []string{"side"}, AllowedKinds: []string{"web"}, MaxTTLSeconds: 60, ExpiresInSeconds: 600}); !errors.Is(err, placement.ErrUnsupportedContent) {
		t.Fatalf("web token before web-placements capability = %v", err)
	}
	if err := repository.PutCapabilities(ctx, nodeID, client.CapabilityReport{Platform: "web", Architecture: "wasm", ProtocolVersion: canonical.ProtocolV1, RendererVersion: "1", ProfileID: "browser",
		Features: []string{canonical.FeatureComposition, placement.FeatureWebPlacements}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Post(ctx, nodeID, "side", operator, "placement-web-0002", page); err != nil {
		t.Fatalf("web placement after web-placements capability = %v", err)
	}

	issued, err := service.IssueToken(ctx, actorID, nodeID, placement.TokenInput{Name: "Agent", ZoneIDs: []string{"ticker"}, AllowedKinds: []string{"text"}, MaxTTLSeconds: 30, ExpiresInSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := authService.Authenticate(ctx, issued.Token)
	if err != nil || !slices.Equal(agent.Scopes, []string{placement.Scope}) {
		t.Fatalf("placement token actor = %#v, %v", agent, err)
	}
	if _, err := service.Principal(ctx, agent, otherNodeID); !errors.Is(err, placement.ErrForbidden) {
		t.Fatalf("token on another node = %v", err)
	}
	principal, err := service.Principal(ctx, agent, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	for name, attempt := range map[string]struct {
		input placement.PostInput
		want  error
	}{
		"kind outside grant": {clip, placement.ErrForbidden},
		"ttl over token":     {placement.PostInput{Content: text.Content, TTLSeconds: 31}, placement.ErrRejected},
	} {
		if _, err := service.Post(ctx, nodeID, "ticker", principal, "agent-reject-"+name, attempt.input); !errors.Is(err, attempt.want) {
			t.Fatalf("%s: error = %v, want %v", name, err, attempt.want)
		}
	}
	short := placement.PostInput{Content: text.Content, TTLSeconds: 30}
	agentPlacement, err := service.Post(ctx, nodeID, "ticker", principal, "agent-post-0001", short)
	if err != nil {
		t.Fatal(err)
	}
	if agentPlacement.CreatedBy != agent.ID || agentPlacement.CreatedBy == actorID {
		t.Fatalf("agent placement attribution = %#v", agentPlacement)
	}
	if allowed, _ := repository.AuthorizeArtifact(ctx, nodeID, clipDigest); allowed {
		t.Fatal("a superseded media placement must lose artifact authorization")
	}
	expired := placement.Service{Repository: repository, Now: func() time.Time { return time.Now().Add(2 * time.Hour) }}
	if _, err := expired.Principal(ctx, agent, nodeID); !errors.Is(err, placement.ErrTokenExpired) {
		t.Fatalf("expired token = %v", err)
	}
	if desired, digest := generation(); desired != first.DesiredGeneration || digest != first.ReleaseDigest {
		t.Fatalf("placements changed the assignment: generation %d digest %s", desired, digest)
	}
	if err := service.RevokeToken(ctx, otherNodeID, issued.ID); !errors.Is(err, placement.ErrTokenNotFound) {
		t.Fatalf("revoking through another node = %v", err)
	}
	// Revocation while a post waits for the node lock: the token row is
	// re-read under the lock, so the stale principal cannot supersede.
	if err := withHeldNode(t, db, nodeID, func(start func(func() error)) {
		start(func() error {
			_, err := service.Post(ctx, nodeID, "ticker", principal, "agent-post-revoked-0001", short)
			return err
		})
		if err := service.RevokeToken(ctx, nodeID, issued.ID); err != nil {
			t.Fatal(err)
		}
	}); !errors.Is(err, auth.ErrTokenRevoked) {
		t.Fatalf("post by a token revoked while waiting = %v", err)
	}
	if snapshot, _ := service.Snapshot(ctx, nodeID, operator); !slices.ContainsFunc(snapshot.Placements, func(p protocol.Placement) bool { return p.ID == agentPlacement.ID }) {
		t.Fatalf("revoked token replaced the zone: %#v", snapshot)
	}
	if _, err := authService.Authenticate(ctx, issued.Token); !errors.Is(err, auth.ErrTokenRevoked) {
		t.Fatalf("revoked placement token = %v", err)
	}

	// Expiry while a post waits: acceptance time is taken after the lock.
	var offset atomic.Int64
	clocked := placement.Service{Repository: repository, Issue: authService.Create, Now: func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }}
	shortLived, err := clocked.IssueToken(ctx, actorID, nodeID, placement.TokenInput{Name: "Short", ZoneIDs: []string{"ticker"}, AllowedKinds: []string{"text"}, MaxTTLSeconds: 30, ExpiresInSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	shortAgent, err := authService.Authenticate(ctx, shortLived.Token)
	if err != nil {
		t.Fatal(err)
	}
	shortPrincipal, err := clocked.Principal(ctx, shortAgent, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if err := withHeldNode(t, db, nodeID, func(start func(func() error)) {
		start(func() error {
			_, err := clocked.Post(ctx, nodeID, "ticker", shortPrincipal, "agent-post-expired-0001", short)
			return err
		})
		offset.Store(int64(2 * time.Minute))
	}); !errors.Is(err, placement.ErrTokenExpired) {
		t.Fatalf("post by a token that expired while waiting = %v", err)
	}

	// A token row can also block after the node lock. Expiry must be checked
	// after that wait, for both replacing and deleting the current content.
	for _, operation := range []string{"post", "delete"} {
		t.Run("expiry_during_token_lock_"+operation, func(t *testing.T) {
			offset.Store(0)
			current, err := service.Post(ctx, nodeID, "ticker", operator, "operator-before-token-wait-"+operation, text)
			if err != nil {
				t.Fatal(err)
			}
			before := revision()
			err = withHeldPlacementToken(t, db, shortLived.ID, func() error {
				if operation == "delete" {
					return clocked.Delete(ctx, nodeID, current.ID, shortPrincipal, "agent-delete-token-wait-0001")
				}
				_, err := clocked.Post(ctx, nodeID, "ticker", shortPrincipal, "agent-post-token-wait-0001", short)
				return err
			}, func() { offset.Store(int64(2 * time.Minute)) })
			if !errors.Is(err, placement.ErrTokenExpired) {
				t.Fatalf("expired %s after token lock = %v", operation, err)
			}
			snapshot, err := service.Snapshot(ctx, nodeID, operator)
			if err != nil || revision() != before || !slices.ContainsFunc(snapshot.Placements, func(p protocol.Placement) bool { return p.ID == current.ID }) {
				t.Fatalf("expired authority changed content or revision: %#v, %v", snapshot, err)
			}
		})
	}

	beforePause, err := service.Snapshot(ctx, nodeID, operator)
	if err != nil || len(beforePause.Placements) == 0 {
		t.Fatal("missing placement before interruption", err)
	}
	if _, err := db.Exec(`UPDATE artifacts SET duration_seconds=17 WHERE digest=$1`, clipDigest); err != nil {
		t.Fatal(err)
	}
	override, err := assigner.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: &ReturnPolicy{UntilEnd: true}}), assignment.Mutation{ActorID: actorID, IdempotencyKey: "interrupt-0000000001"}, nodeID, assignment.Target{MediaID: clipMedia})
	if err != nil {
		t.Fatal(err)
	}
	digest := override.Assignment.ReleaseDigest
	if _, err := repository.RecordReport(ctx, nodeID, client.NodeReport{EventEpoch: nodeID, Sequence: 1, ObservedGeneration: 2, DesiredGenerationSeen: 2, RenderingReleaseDigest: &digest, CurrentContent: &client.CurrentContent{ReleaseDigest: digest, State: "playing"}}); err != nil {
		t.Fatal(err)
	}
	var armed bool
	if err := db.QueryRow(`SELECT deadline=i.started_at+interval '17 seconds' FROM node_overrides o JOIN playback_intervals i ON i.assignment_id=o.assignment_id WHERE o.node_id=$1`, nodeID).Scan(&armed); err != nil || !armed {
		t.Fatal("duration timer not armed by observation", err)
	}
	resumed, changed, err := repository.ClearOverride(ctx, nodeID, 2, actorID, "cleared", "")
	if err != nil || !changed || resumed.ReleaseDigest != first.ReleaseDigest || resumed.DeliveryMode != first.DeliveryMode {
		t.Fatalf("resume %+v: %v", resumed, err)
	}
	if back, err := service.Snapshot(ctx, nodeID, operator); err != nil || back.AssignmentID != resumed.ID || len(back.Placements) != len(beforePause.Placements) || back.Placements[0].ID != beforePause.Placements[0].ID {
		t.Fatalf("lost placement on return: %+v %v", back, err)
	}
	// Rendering-only players still get a measured fallback, but never a
	// fabricated observed interval.
	legacy, err := assigner.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: &ReturnPolicy{UntilEnd: true}}), assignment.Mutation{ActorID: actorID, IdempotencyKey: "interrupt-legacy-0002"}, nodeID, assignment.Target{MediaID: clipMedia})
	if err != nil {
		t.Fatal(err)
	}
	gen := legacy.Assignment.DesiredGeneration
	if _, err := repository.RecordReport(ctx, nodeID, client.NodeReport{EventEpoch: nodeID, Sequence: 2, ObservedGeneration: gen, DesiredGenerationSeen: gen, RenderingReleaseDigest: &digest}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT deadline IS NOT NULL AND NOT EXISTS(SELECT FROM playback_intervals WHERE assignment_id=o.assignment_id) FROM node_overrides o WHERE node_id=$1`, nodeID).Scan(&armed); err != nil || !armed {
		t.Fatal("legacy fallback", err)
	}
	// A signed guide may promote its current release, but it has no
	// placement owner credential. It cannot strand the paused composition.
	guide, _, err := repository.CreateWebMedia(ctx, media.Mutation{ActorID: actorID}, media.Media{ID: "00000000-0000-4000-8000-000000000313", Title: "Guide", URL: "https://apps.example/guide/?deployment=campus", AppAccess: true})
	if err != nil {
		t.Fatal(err)
	}
	temporary, err := assigner.AssignTarget(WithPlayback(ctx, PlaybackRequest{Policy: &ReturnPolicy{}}), assignment.Mutation{ActorID: actorID, IdempotencyKey: "protected-guide-0001"}, nodeID, assignment.Target{MediaID: guide.ID})
	if err != nil {
		t.Fatal(err)
	}
	gen = temporary.Assignment.DesiredGeneration
	if err := repository.AdvanceChoice(ctx, nodeID, gen, gen); !errors.Is(err, signals.ErrStale) {
		t.Fatal("app discarded an active placement", err)
	}
	if _, changed, err := repository.ClearOverride(ctx, nodeID, gen, actorID, "cleared", ""); err != nil || !changed {
		t.Fatal("lost protected composition", err)
	}
	if back, err := service.Snapshot(ctx, nodeID, operator); err != nil || len(back.Placements) != len(beforePause.Placements) || back.Placements[0].ID != beforePause.Placements[0].ID {
		t.Fatal("lost protected placement", err)
	}
	beforeReassign := revision()
	second := assign("assign-composition-0002", gen+1)
	after, err := service.Snapshot(ctx, nodeID, operator)
	if err != nil || after.AssignmentID != second.ID || len(after.Placements) != 0 || revision() <= beforeReassign {
		t.Fatalf("reassignment must end placements and advance the revision: %#v, %v", after, err)
	}
	if second.ReleaseDigest != first.ReleaseDigest {
		t.Fatalf("unchanged composition must reuse its release: %s vs %s", second.ReleaseDigest, first.ReleaseDigest)
	}
}

// withHeldNode holds the node's row lock in another transaction while body
// starts an operation (which then waits for the lock) and changes state. It
// releases the lock afterwards and returns the operation's result, so the
// operation always observes body's changes regardless of scheduling.
func withHeldNode(t *testing.T, db *sql.DB, nodeID string, body func(start func(func() error))) error {
	t.Helper()
	ctx := context.Background()
	held, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	if _, err := held.ExecContext(ctx, `SELECT id FROM nodes WHERE id = $1 FOR UPDATE`, nodeID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	started := false
	body(func(operation func() error) {
		started = true
		go func() { done <- operation() }()
	})
	if !started {
		t.Fatal("operation was not started")
	}
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// Wait for PostgreSQL to observe the blocked mutation before advancing time;
// this exercises the authorization-lock boundary independently of scheduling.
func withHeldPlacementToken(t *testing.T, db *sql.DB, tokenID string, operation func() error, whileBlocked func()) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	held, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	var blocker int
	if err := held.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM admin_tokens WHERE id = $1 FOR UPDATE`, tokenID).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- operation() }()
	for {
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, blocker).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("mutation did not wait for token authorization: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	whileBlocked()
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	return <-done
}
