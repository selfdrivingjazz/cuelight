package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/compositions"
	controlrelease "github.com/selfdrivingjazz/cuelight/internal/control/release"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

var (
	_ compositions.Repository           = (*Store)(nil)
	_ controlrelease.CompositionCatalog = (*Store)(nil)
	_ assignment.FeatureReader          = (*Store)(nil)
)

// NodeFeatures reads the features of the node's latest capability report.
func (s *Store) NodeFeatures(ctx context.Context, nodeID string) ([]string, bool, error) {
	var features []byte
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT COALESCE(report->'features', '[]'::jsonb) FROM node_capability_reports WHERE node_id = $1`, nodeID).Scan(&features)
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, wrap("read node features", err)
	}
	var result []string
	if err := json.Unmarshal(features, &result); err != nil {
		return nil, false, fmt.Errorf("decode node features: %w", err)
	}
	return result, true, nil
}

const compositionCreateOperation = "composition.create"

func compositionTime(m compositions.Mutation) time.Time {
	if m.Now.IsZero() {
		return time.Now().UTC()
	}
	return m.Now.UTC()
}

func compositionError(operation string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sql.ErrNoRows), postgresCode(err) == invalidTextRepresentation:
		return compositions.ErrNotFound
	case postgresCode(err) == "23505":
		return compositions.ErrNameConflict
	default:
		return fmt.Errorf("PostgreSQL %s: %w", operation, err)
	}
}

// compositionMedia resolves a file media item to its original artifact.
// Unknown IDs and web items are unavailable for compositions.
func (s *Store) compositionMedia(ctx context.Context, mediaID string) (compositions.MediaArtifact, error) {
	if !webItemIDPattern.MatchString(mediaID) {
		return compositions.MediaArtifact{}, fmt.Errorf("%w: unknown media %q", compositions.ErrMediaUnavailable, mediaID)
	}
	var artifact compositions.MediaArtifact
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT r.digest, r.size_bytes, r.media_type, r.state
		FROM media m
		JOIN asset_artifacts aa ON aa.asset_id = m.asset_id AND aa.role = 'original'
		JOIN artifacts r ON r.digest = aa.artifact_digest
		WHERE m.id = $1 AND m.kind = 'file'`, mediaID).Scan(&artifact.Digest, &artifact.Size, &artifact.MediaType, &artifact.State)
	if errors.Is(err, sql.ErrNoRows) {
		return compositions.MediaArtifact{}, fmt.Errorf("%w: %q is not a file media item", compositions.ErrMediaUnavailable, mediaID)
	}
	if err != nil {
		return compositions.MediaArtifact{}, wrap("resolve composition media", err)
	}
	return artifact, nil
}

func (s *Store) compositionResolver(ctx context.Context) compositions.MediaResolver {
	return func(mediaID string) (compositions.MediaArtifact, error) { return s.compositionMedia(ctx, mediaID) }
}

func (s *Store) CreateComposition(ctx context.Context, mutation compositions.Mutation, input compositions.Input) (compositions.Composition, error) {
	if mutation.ActorID == "" || mutation.IdempotencyKey == "" {
		return compositions.Composition{}, fmt.Errorf("%w: actor and idempotency key are required", compositions.ErrInvalid)
	}
	requestHash, err := jsonDigest(input)
	if err != nil {
		return compositions.Composition{}, err
	}
	var id string
	err = s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		claim, err := tx.ExecContext(txCtx, `
			INSERT INTO media_idempotency_records (operation, actor_id, key, request_hash)
			VALUES ($1, $2, $3, $4) ON CONFLICT (operation, actor_id, key) DO NOTHING`,
			compositionCreateOperation, mutation.ActorID, mutation.IdempotencyKey, requestHash)
		if err != nil {
			return wrap("claim composition idempotency key", err)
		}
		claimed, err := claim.RowsAffected()
		if err != nil {
			return wrap("inspect composition idempotency claim", err)
		}
		if claimed == 0 {
			var storedHash string
			var responseID sql.NullString
			if err := tx.QueryRowContext(txCtx, `
				SELECT request_hash, response_id::text FROM media_idempotency_records
				WHERE operation = $1 AND actor_id = $2 AND key = $3 FOR UPDATE`,
				compositionCreateOperation, mutation.ActorID, mutation.IdempotencyKey).Scan(&storedHash, &responseID); err != nil {
				return wrap("lock composition idempotency key", err)
			}
			if storedHash != requestHash || !responseID.Valid {
				return compositions.ErrIdempotencyConflict
			}
			id = responseID.String
			return nil
		}
		normalized, err := compositions.Normalize(input, s.compositionResolver(txCtx))
		if err != nil {
			return err
		}
		layers, err := json.Marshal(normalized.Layers)
		if err != nil {
			return fmt.Errorf("encode composition layers: %w", err)
		}
		if id, err = s.newUUID(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(txCtx, `
			INSERT INTO compositions (id, name, description, width, height, layers, version, created_by, updated_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 1, $7, $7, $8, $8)`,
			id, normalized.Name, normalized.Description, normalized.Width, normalized.Height, layers, mutation.ActorID, compositionTime(mutation)); err != nil {
			return compositionError("create composition", err)
		}
		_, err = tx.ExecContext(txCtx, `
			UPDATE media_idempotency_records SET response_id = $4
			WHERE operation = $1 AND actor_id = $2 AND key = $3`, compositionCreateOperation, mutation.ActorID, mutation.IdempotencyKey, id)
		return wrap("record composition idempotency response", err)
	})
	if err != nil {
		return compositions.Composition{}, err
	}
	return s.Composition(ctx, id)
}

func (s *Store) Composition(ctx context.Context, id string) (compositions.Composition, error) {
	return s.composition(ctx, s.q(ctx), id, false)
}

func (s *Store) composition(ctx context.Context, q queryer, id string, lock bool) (compositions.Composition, error) {
	query := `SELECT id::text, name, description, width, height, layers, version, created_by::text, updated_by::text, created_at, updated_at
		FROM compositions WHERE id = $1`
	if lock {
		query += ` FOR UPDATE`
	}
	var value compositions.Composition
	var layers []byte
	err := q.QueryRowContext(ctx, query, id).Scan(&value.ID, &value.Name, &value.Description, &value.Width, &value.Height, &layers,
		&value.Version, &value.CreatedBy, &value.UpdatedBy, &value.CreatedAt, &value.UpdatedAt)
	if err != nil {
		return compositions.Composition{}, compositionError("get composition", err)
	}
	if err := json.Unmarshal(layers, &value.Layers); err != nil {
		return compositions.Composition{}, fmt.Errorf("decode composition %s layers: %w", id, err)
	}
	if value.Layers == nil {
		value.Layers = []canonical.CompositionLayer{}
	}
	return value, nil
}

func (s *Store) ListCompositions(ctx context.Context, cursor string, limit int) (compositions.Page, error) {
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}
	query := `SELECT id::text FROM compositions`
	args := []any{}
	if cursor != "" {
		query += ` WHERE id > $1`
		args = append(args, cursor)
	}
	query += ` ORDER BY id LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit+1)
	rows, err := s.q(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		if postgresCode(err) == invalidTextRepresentation {
			return compositions.Page{}, fmt.Errorf("%w: invalid cursor", compositions.ErrInvalid)
		}
		return compositions.Page{}, compositionError("list compositions", err)
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return compositions.Page{}, compositionError("scan composition", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return compositions.Page{}, compositionError("iterate compositions", err)
	}
	rows.Close()
	result := compositions.Page{Items: []compositions.Composition{}}
	if len(ids) > limit {
		ids = ids[:limit]
		result.HasMore, result.NextCursor = true, ids[len(ids)-1]
	}
	for _, id := range ids {
		value, err := s.Composition(ctx, id)
		if err != nil {
			return compositions.Page{}, err
		}
		result.Items = append(result.Items, value)
	}
	return result, nil
}

func (s *Store) UpdateComposition(ctx context.Context, mutation compositions.Mutation, id string, input compositions.Input) (compositions.Composition, error) {
	if mutation.ActorID == "" || mutation.ExpectedVersion <= 0 {
		return compositions.Composition{}, fmt.Errorf("%w: actor and expected version are required", compositions.ErrInvalid)
	}
	err := s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		current, err := s.composition(txCtx, tx, id, true)
		if err != nil {
			return err
		}
		if current.Version != mutation.ExpectedVersion {
			return compositions.ErrVersionConflict
		}
		normalized, err := compositions.Normalize(input, s.compositionResolver(txCtx))
		if err != nil {
			return err
		}
		layers, err := json.Marshal(normalized.Layers)
		if err != nil {
			return fmt.Errorf("encode composition layers: %w", err)
		}
		_, err = tx.ExecContext(txCtx, `
			UPDATE compositions SET name = $2, description = $3, width = $4, height = $5, layers = $6,
			       version = version + 1, updated_by = $7, updated_at = $8
			WHERE id = $1`, id, normalized.Name, normalized.Description, normalized.Width, normalized.Height, layers, mutation.ActorID, compositionTime(mutation))
		return compositionError("update composition", err)
	})
	if err != nil {
		return compositions.Composition{}, err
	}
	return s.Composition(ctx, id)
}

// DeleteComposition refuses while a profile screen or any node's current
// assignment targets the composition. Older assignment history keeps its
// release and loses only the composition reference.
func (s *Store) DeleteComposition(ctx context.Context, mutation compositions.Mutation, id string) error {
	return s.inTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		current, err := s.composition(txCtx, tx, id, true)
		if err != nil {
			return err
		}
		if mutation.ExpectedVersion > 0 && current.Version != mutation.ExpectedVersion {
			return compositions.ErrVersionConflict
		}
		var inUse bool
		if err := tx.QueryRowContext(txCtx, `
			SELECT EXISTS (SELECT 1 FROM profile_screens WHERE composition_id = $1)
			    OR EXISTS (
			      SELECT 1 FROM (
			        SELECT DISTINCT ON (node_id) composition_id
			        FROM assignments ORDER BY node_id, desired_generation DESC
			      ) latest WHERE latest.composition_id = $1)`, id).Scan(&inUse); err != nil {
			return wrap("check composition references", err)
		}
		if inUse {
			return compositions.ErrInUse
		}
		_, err = tx.ExecContext(txCtx, `DELETE FROM compositions WHERE id = $1`, id)
		if postgresCode(err) == "23503" {
			return compositions.ErrInUse
		}
		return compositionError("delete composition", err)
	})
}

// TargetComposition resolves a composition to its published presentation
// for assignment publication.
func (s *Store) TargetComposition(ctx context.Context, id string) (controlrelease.CompositionTarget, error) {
	if !webItemIDPattern.MatchString(id) {
		return controlrelease.CompositionTarget{}, assignment.ErrTargetNotFound
	}
	value, err := s.Composition(ctx, id)
	if errors.Is(err, compositions.ErrNotFound) {
		return controlrelease.CompositionTarget{}, assignment.ErrTargetNotFound
	}
	if err != nil {
		return controlrelease.CompositionTarget{}, err
	}
	presentation, artifacts, err := compositions.Resolve(value.ID, value.Width, value.Height, value.Layers, s.compositionResolver(ctx))
	if err != nil {
		return controlrelease.CompositionTarget{}, err
	}
	target := controlrelease.CompositionTarget{Presentation: presentation, Artifacts: make([]controlrelease.Artifact, len(artifacts))}
	for index, artifact := range artifacts {
		target.Artifacts[index] = controlrelease.Artifact{Digest: artifact.Digest, Size: artifact.Size, MediaType: artifact.MediaType, State: artifact.State}
	}
	return target, nil
}
