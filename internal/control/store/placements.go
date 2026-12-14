package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

var _ placement.Repository = (*Store)(nil)

// lockPlacementNode serializes placement mutations with assignment changes,
// which lock the same node row.
func lockPlacementNode(ctx context.Context, tx *sql.Tx, nodeID string) error {
	var locked string
	err := tx.QueryRowContext(ctx, `SELECT id::text FROM nodes WHERE id = $1 FOR UPDATE`, nodeID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return pki.ErrNodeNotFound
	}
	return wrap("lock placement node", err)
}

func bumpPlacementRevision(ctx context.Context, tx *sql.Tx, nodeID string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO node_placement_state (node_id, revision) VALUES ($1, 1)
		ON CONFLICT (node_id) DO UPDATE SET revision = node_placement_state.revision + 1`, nodeID)
	return wrap("advance placement revision", err)
}

// endPlacements removes every placement on the node and advances its
// revision. Assignment changes call it inside the assignment transaction.
func endPlacements(ctx context.Context, tx *sql.Tx, nodeID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM node_placements WHERE node_id = $1`, nodeID); err != nil {
		return wrap("end placements", err)
	}
	return bumpPlacementRevision(ctx, tx, nodeID)
}

// placementReplay reports a recorded response for the key, or ErrIdempotency
// Conflict when the key was used for a different request on this node.
func placementReplay(ctx context.Context, tx *sql.Tx, nodeID, actorID, key, digest string) ([]byte, bool, error) {
	var storedDigest string
	var response []byte
	err := tx.QueryRowContext(ctx, `
		SELECT request_digest, response FROM placement_idempotency_records
		WHERE node_id = $1 AND actor_id = $2 AND key = $3`, nodeID, actorID, key).Scan(&storedDigest, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, wrap("read placement idempotency record", err)
	}
	if storedDigest != digest {
		return nil, false, placement.ErrIdempotencyConflict
	}
	return response, true, nil
}

func recordPlacementReplay(ctx context.Context, tx *sql.Tx, nodeID, actorID, key, operation, digest string, response []byte, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM placement_idempotency_records WHERE node_id = $1 AND created_at < $2`,
		nodeID, now.Add(-placement.IdempotencyRetention())); err != nil {
		return wrap("prune placement idempotency records", err)
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO placement_idempotency_records (node_id, actor_id, key, operation, request_digest, response, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, nodeID, actorID, key, operation, digest, response, now)
	if postgresCode(err) == "23505" {
		return placement.ErrIdempotencyConflict
	}
	return wrap("record placement idempotency response", err)
}

// placementBinding loads the node's current assignment and, for composition
// releases, the signed composition.
func (s *Store) placementBinding(ctx context.Context, tx *sql.Tx, nodeID string) (placement.Binding, error) {
	features, _, err := s.NodeFeatures(ctx, nodeID)
	if err != nil {
		return placement.Binding{}, err
	}
	binding := placement.Binding{Resolve: s.compositionResolver(ctx), Features: features}
	var releaseID string
	err = tx.QueryRowContext(ctx, `
		SELECT id::text, release_id::text FROM assignments
		WHERE node_id = $1 ORDER BY desired_generation DESC LIMIT 1`, nodeID).Scan(&binding.AssignmentID, &releaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return binding, nil
	}
	if err != nil {
		return placement.Binding{}, wrap("read placement assignment", err)
	}
	envelope, err := s.releaseEnvelope(ctx, tx, releaseID)
	if err != nil {
		return placement.Binding{}, err
	}
	if composition, ok := envelope.Payload.CompositionPlayback(); ok {
		binding.Composition = &composition
	}
	return binding, nil
}

// refreshPlacementPrincipal re-reads a token principal inside the node
// transaction. The admin token row is share-locked until commit, so a
// concurrent revocation either committed first (and is seen here) or waits
// for this mutation. Callers take the acceptance time and validate grant expiry
// after this helper returns: acquiring the token lock may itself have waited.
func refreshPlacementPrincipal(ctx context.Context, tx *sql.Tx, nodeID string, principal placement.Principal) (placement.Principal, error) {
	if principal.TokenID == "" {
		return principal, nil
	}
	var revokedAt sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT revoked_at FROM admin_tokens WHERE id = $1 FOR SHARE`, principal.TokenID).Scan(&revokedAt)
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return placement.Principal{}, auth.ErrInvalidCredential
	}
	if err != nil {
		return placement.Principal{}, wrap("lock placement principal token", err)
	}
	if revokedAt.Valid {
		return placement.Principal{}, auth.ErrTokenRevoked
	}
	if principal.Grant == nil {
		return principal, nil
	}
	grant, err := scanPlacementGrant(tx.QueryRowContext(ctx, placementGrantSelect+` WHERE g.token_id = $1`, principal.TokenID))
	if errors.Is(err, sql.ErrNoRows) {
		return placement.Principal{}, placement.ErrForbidden
	}
	if err != nil {
		return placement.Principal{}, wrap("read placement grant", err)
	}
	if grant.NodeID != nodeID {
		return placement.Principal{}, fmt.Errorf("%w: another screen", placement.ErrForbidden)
	}
	principal.Grant = &grant
	return principal, nil
}

// acceptanceTime is taken after all authorization locks so time spent waiting
// for either the node or token row never extends a credential.
func acceptanceTime(clock func() time.Time, fallback time.Time) time.Time {
	if clock != nil {
		return clock().UTC()
	}
	if fallback.IsZero() {
		return time.Now().UTC()
	}
	return fallback.UTC()
}

func (s *Store) PostPlacement(ctx context.Context, request placement.PostRequest, accept func(placement.Binding, placement.PostRequest) (placement.Accepted, error)) (protocol.Placement, error) {
	var result protocol.Placement
	err := s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		if err := lockPlacementNode(txCtx, tx, request.NodeID); err != nil {
			return err
		}
		principal, err := refreshPlacementPrincipal(txCtx, tx, request.NodeID, request.Principal)
		if err != nil {
			return err
		}
		request.Now = acceptanceTime(request.Clock, request.Now)
		if principal.Grant != nil && !principal.Grant.Active(request.Now) {
			return placement.ErrTokenExpired
		}
		request.Principal = principal
		actorID := request.Principal.ActorID
		response, replayed, err := placementReplay(txCtx, tx, request.NodeID, actorID, request.IdempotencyKey, request.RequestDigest)
		if err != nil {
			return err
		}
		if replayed {
			return json.Unmarshal(response, &result)
		}
		binding, err := s.placementBinding(txCtx, tx, request.NodeID)
		if err != nil {
			return err
		}
		accepted, err := accept(binding, request)
		if err != nil {
			return err
		}
		id, err := s.newUUID()
		if err != nil {
			return err
		}
		content, err := json.Marshal(accepted.Content)
		if err != nil {
			return fmt.Errorf("encode placement content: %w", err)
		}
		createdAt := request.Now.UTC().Truncate(time.Millisecond)
		// Supersede: the zone's previous placement is removed for good.
		if _, err := tx.ExecContext(txCtx, `DELETE FROM node_placements WHERE node_id = $1 AND (zone_id = $2 OR expires_at <= $3)`,
			request.NodeID, request.ZoneID, createdAt); err != nil {
			return wrap("supersede placement", err)
		}
		var tokenID any
		if request.Principal.TokenID != "" {
			tokenID = request.Principal.TokenID
		}
		if _, err := tx.ExecContext(txCtx, `
			INSERT INTO node_placements (id, node_id, assignment_id, zone_id, kind, content, artifact_digest, created_by, token_id, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, $9, $10, $11)`,
			id, request.NodeID, binding.AssignmentID, request.ZoneID, string(accepted.Content.Kind), content, accepted.ArtifactDigest,
			actorID, tokenID, createdAt, accepted.ExpiresAt); err != nil {
			return wrap("insert placement", err)
		}
		if err := bumpPlacementRevision(txCtx, tx, request.NodeID); err != nil {
			return err
		}
		result = protocol.Placement{
			ID: id, NodeID: request.NodeID, AssignmentID: binding.AssignmentID, ZoneID: request.ZoneID, Content: accepted.Content,
			CreatedBy: actorID, CreatedAt: placement.FormatTime(createdAt), ExpiresAt: placement.FormatTime(accepted.ExpiresAt),
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("encode placement response: %w", err)
		}
		return recordPlacementReplay(txCtx, tx, request.NodeID, actorID, request.IdempotencyKey, "post", request.RequestDigest, encoded, createdAt)
	})
	return result, err
}

func (s *Store) DeletePlacement(ctx context.Context, request placement.DeleteRequest) error {
	return s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		if err := lockPlacementNode(txCtx, tx, request.NodeID); err != nil {
			return err
		}
		principal, err := refreshPlacementPrincipal(txCtx, tx, request.NodeID, request.Principal)
		if err != nil {
			return err
		}
		request.Now = acceptanceTime(request.Clock, request.Now)
		if principal.Grant != nil && !principal.Grant.Active(request.Now) {
			return placement.ErrTokenExpired
		}
		request.Principal = principal
		actorID := request.Principal.ActorID
		if _, replayed, err := placementReplay(txCtx, tx, request.NodeID, actorID, request.IdempotencyKey, request.RequestDigest); err != nil || replayed {
			return err
		}
		if !webItemIDPattern.MatchString(request.PlacementID) {
			return placement.ErrNotFound
		}
		var zoneID string
		err = tx.QueryRowContext(txCtx, `
			SELECT zone_id FROM node_placements
			WHERE id = $1 AND node_id = $2 AND expires_at > $3
			  AND assignment_id = (SELECT id FROM assignments WHERE node_id = $2 ORDER BY desired_generation DESC LIMIT 1)`,
			request.PlacementID, request.NodeID, request.Now).Scan(&zoneID)
		if errors.Is(err, sql.ErrNoRows) {
			return placement.ErrNotFound
		}
		if err != nil {
			return wrap("read placement", err)
		}
		if grant := request.Principal.Grant; grant != nil && (grant.NodeID != request.NodeID || !grant.AllowsZone(zoneID)) {
			return fmt.Errorf("%w: zone %q", placement.ErrForbidden, zoneID)
		}
		// Deleting by ID only ever removes this exact row; a successor in the
		// same zone has a different ID and is untouched.
		if _, err := tx.ExecContext(txCtx, `DELETE FROM node_placements WHERE id = $1 AND node_id = $2`, request.PlacementID, request.NodeID); err != nil {
			return wrap("delete placement", err)
		}
		if err := bumpPlacementRevision(txCtx, tx, request.NodeID); err != nil {
			return err
		}
		return recordPlacementReplay(txCtx, tx, request.NodeID, actorID, request.IdempotencyKey, "delete", request.RequestDigest, nil, request.Now)
	})
}

func (s *Store) ClearPlacements(ctx context.Context, request placement.ClearRequest) error {
	return s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		if err := lockPlacementNode(txCtx, tx, request.NodeID); err != nil {
			return err
		}
		if _, replayed, err := placementReplay(txCtx, tx, request.NodeID, request.ActorID, request.IdempotencyKey, request.RequestDigest); err != nil || replayed {
			return err
		}
		if err := endPlacements(txCtx, tx, request.NodeID); err != nil {
			return err
		}
		return recordPlacementReplay(txCtx, tx, request.NodeID, request.ActorID, request.IdempotencyKey, "clear", request.RequestDigest, nil, request.Now)
	})
}

func (s *Store) PlacementRevision(ctx context.Context, nodeID string) (int64, error) {
	var revision int64
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT COALESCE((SELECT revision FROM node_placement_state WHERE node_id = n.id), 0)
		FROM nodes n WHERE n.id = $1`, nodeID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return 0, pki.ErrNodeNotFound
	}
	return revision, wrap("read placement revision", err)
}

// PlacementSnapshot reads the revision before the placements, so a racing
// change can only make the snapshot newer than its revision; the next feed
// poll then returns at once instead of missing the change.
func (s *Store) PlacementSnapshot(ctx context.Context, nodeID string, now time.Time) (protocol.PlacementSnapshot, error) {
	revision, err := s.PlacementRevision(ctx, nodeID)
	if err != nil {
		return protocol.PlacementSnapshot{}, err
	}
	snapshot := protocol.PlacementSnapshot{Revision: strconv.FormatInt(revision, 10), ServerTime: placement.FormatTime(now), Placements: []protocol.Placement{}}
	err = s.q(ctx).QueryRowContext(ctx, `
		SELECT COALESCE((SELECT id::text FROM assignments WHERE node_id = $1 ORDER BY desired_generation DESC LIMIT 1), '')`, nodeID).Scan(&snapshot.AssignmentID)
	if err != nil {
		return protocol.PlacementSnapshot{}, wrap("read placement assignment", err)
	}
	if snapshot.AssignmentID == "" {
		return snapshot, nil
	}
	rows, err := s.q(ctx).QueryContext(ctx, `
		SELECT id::text, assignment_id::text, zone_id, content, created_by::text, created_at, expires_at
		FROM node_placements
		WHERE node_id = $1 AND assignment_id = $2 AND expires_at > $3
		ORDER BY zone_id`, nodeID, snapshot.AssignmentID, now)
	if err != nil {
		return protocol.PlacementSnapshot{}, wrap("list placements", err)
	}
	defer rows.Close()
	for rows.Next() {
		item := protocol.Placement{NodeID: nodeID}
		var content []byte
		var createdAt, expiresAt time.Time
		if err := rows.Scan(&item.ID, &item.AssignmentID, &item.ZoneID, &content, &item.CreatedBy, &createdAt, &expiresAt); err != nil {
			return protocol.PlacementSnapshot{}, wrap("scan placement", err)
		}
		if err := json.Unmarshal(content, &item.Content); err != nil {
			return protocol.PlacementSnapshot{}, fmt.Errorf("decode placement %s content: %w", item.ID, err)
		}
		item.CreatedAt, item.ExpiresAt = placement.FormatTime(createdAt), placement.FormatTime(expiresAt)
		snapshot.Placements = append(snapshot.Placements, item)
	}
	return snapshot, wrap("iterate placements", rows.Err())
}

func (s *Store) CreatePlacementToken(ctx context.Context, grant placement.Grant, issue func(context.Context, string) (auth.CreatedToken, error)) (auth.CreatedToken, placement.Grant, error) {
	var created auth.CreatedToken
	err := s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		var node string
		err := tx.QueryRowContext(txCtx, `SELECT id::text FROM nodes WHERE id = $1`, grant.NodeID).Scan(&node)
		if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
			return pki.ErrNodeNotFound
		}
		if err != nil {
			return wrap("read placement token node", err)
		}
		actorID, err := s.newUUID()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(txCtx, `INSERT INTO actors (id, name) VALUES ($1, $2)`, actorID, "Placement token: "+grant.Name); err != nil {
			return wrap("create placement token actor", err)
		}
		if created, err = issue(txCtx, actorID); err != nil {
			return err
		}
		kinds := make([]string, len(grant.AllowedKinds))
		for index, kind := range grant.AllowedKinds {
			kinds[index] = string(kind)
		}
		_, err = tx.ExecContext(txCtx, `
			INSERT INTO placement_token_grants (token_id, node_id, name, zone_ids, allowed_kinds, max_ttl_seconds, created_by, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			created.ID, grant.NodeID, grant.Name, grant.ZoneIDs, kinds, grant.MaxTTLSeconds, grant.CreatedBy, grant.CreatedAt, grant.ExpiresAt)
		return wrap("create placement token grant", err)
	})
	if err != nil {
		return auth.CreatedToken{}, placement.Grant{}, err
	}
	grant.TokenID = created.ID
	return created, grant, nil
}

const placementGrantSelect = `SELECT g.token_id::text, g.node_id::text, g.name, array_to_json(g.zone_ids), array_to_json(g.allowed_kinds),
	g.max_ttl_seconds, g.created_by::text, g.created_at, g.expires_at, t.revoked_at
	FROM placement_token_grants g JOIN admin_tokens t ON t.id = g.token_id`

func scanPlacementGrant(row rowScanner) (placement.Grant, error) {
	var grant placement.Grant
	var zones, kinds []byte
	if err := row.Scan(&grant.TokenID, &grant.NodeID, &grant.Name, &zones, &kinds, &grant.MaxTTLSeconds,
		&grant.CreatedBy, &grant.CreatedAt, &grant.ExpiresAt, &grant.RevokedAt); err != nil {
		return placement.Grant{}, err
	}
	if err := json.Unmarshal(zones, &grant.ZoneIDs); err != nil {
		return placement.Grant{}, fmt.Errorf("decode placement grant %s zones: %w", grant.TokenID, err)
	}
	var kindNames []string
	if err := json.Unmarshal(kinds, &kindNames); err != nil {
		return placement.Grant{}, fmt.Errorf("decode placement grant %s kinds: %w", grant.TokenID, err)
	}
	for _, kind := range kindNames {
		grant.AllowedKinds = append(grant.AllowedKinds, canonical.CompositionContentKind(kind))
	}
	return grant, nil
}

func (s *Store) PlacementGrant(ctx context.Context, tokenID string) (placement.Grant, error) {
	grant, err := scanPlacementGrant(s.q(ctx).QueryRowContext(ctx, placementGrantSelect+` WHERE g.token_id = $1`, tokenID))
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return placement.Grant{}, placement.ErrTokenNotFound
	}
	return grant, wrap("read placement grant", err)
}

func (s *Store) ListPlacementTokens(ctx context.Context, nodeID string) ([]placement.Grant, error) {
	if _, err := s.PlacementRevision(ctx, nodeID); err != nil {
		return nil, err
	}
	rows, err := s.q(ctx).QueryContext(ctx, placementGrantSelect+` WHERE g.node_id = $1 ORDER BY g.created_at DESC, g.token_id`, nodeID)
	if err != nil {
		return nil, wrap("list placement tokens", err)
	}
	defer rows.Close()
	grants := []placement.Grant{}
	for rows.Next() {
		grant, err := scanPlacementGrant(rows)
		if err != nil {
			return nil, wrap("scan placement token", err)
		}
		grants = append(grants, grant)
	}
	return grants, wrap("iterate placement tokens", rows.Err())
}

func (s *Store) RevokePlacementToken(ctx context.Context, nodeID, tokenID string, at time.Time) error {
	result, err := s.q(ctx).ExecContext(ctx, `
		UPDATE admin_tokens t SET revoked_at = COALESCE(t.revoked_at, $3)
		FROM placement_token_grants g
		WHERE g.token_id = t.id AND t.id = $1 AND g.node_id = $2`, tokenID, nodeID, at)
	if postgresCode(err) == invalidTextRepresentation {
		return placement.ErrTokenNotFound
	}
	if err != nil {
		return wrap("revoke placement token", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return wrap("inspect placement token revocation", err)
	} else if affected == 0 {
		return placement.ErrTokenNotFound
	}
	return nil
}
