package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

var _ operatorapi.CacheService = (*OperatorAdapter)(nil)

// A screen's override columns take precedence over the fleet row, which takes
// precedence over the built-in default passed as $2..$5.
const effectiveCachePolicy = `
	SELECT COALESCE(n.enabled, f.enabled, $2), COALESCE(n.max_bytes, f.max_bytes, $3),
		COALESCE(n.min_free_bytes, f.min_free_bytes, $4), COALESCE(n.background_bytes_per_sec, f.background_bytes_per_sec, $5),
		COALESCE(n.clear_id::text, '')
	FROM nodes x
	LEFT JOIN node_cache n ON n.node_id = x.id
	LEFT JOIN cache_policy f ON f.singleton
	WHERE x.id = $1`

func (s *Store) nodeCachePolicy(ctx context.Context, nodeID string) (protocol.CachePolicy, error) {
	var p protocol.CachePolicy
	d := protocol.DefaultCachePolicy()
	err := s.q(ctx).QueryRowContext(ctx, effectiveCachePolicy, nodeID, d.Enabled, d.MaxBytes, d.MinFreeBytes, d.BackgroundBytesPerSec).
		Scan(&p.Enabled, &p.MaxBytes, &p.MinFreeBytes, &p.BackgroundBytesPerSec, &p.ClearID)
	if errors.Is(err, sql.ErrNoRows) || postgresCode(err) == invalidTextRepresentation {
		return p, pkiNotFound()
	}
	return p, wrap("read cache policy", err)
}

// SyncCache records a screen's cache report and returns its effective policy.
func (s *Store) SyncCache(ctx context.Context, nodeID string, report protocol.CacheReport) (protocol.CachePolicy, error) {
	payload, err := json.Marshal(report)
	if err != nil {
		return protocol.CachePolicy{}, err
	}
	if _, err := s.q(ctx).ExecContext(ctx, `
		INSERT INTO node_cache (node_id, report, reported_at) VALUES ($1, $2, now())
		ON CONFLICT (node_id) DO UPDATE SET report = EXCLUDED.report, reported_at = EXCLUDED.reported_at`, nodeID, payload); err != nil {
		return protocol.CachePolicy{}, wrap("record cache report", err)
	}
	return s.nodeCachePolicy(ctx, nodeID)
}

// CacheAllowed reports whether saving is on for the screen and its player
// reported its cache within maxAge.
func (s *Store) CacheAllowed(ctx context.Context, nodeID string, maxAge time.Duration) (bool, error) {
	var allowed bool
	err := s.q(ctx).QueryRowContext(ctx, `
		SELECT COALESCE(n.enabled, f.enabled, $2) AND COALESCE(n.reported_at > now() - make_interval(secs => $3), false)
		FROM node_cache n LEFT JOIN cache_policy f ON f.singleton
		WHERE n.node_id = $1`, nodeID, protocol.DefaultCachePolicy().Enabled, maxAge.Seconds()).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return allowed, wrap("check cache allowed", err)
}

func (a *OperatorAdapter) GetCachePolicy(ctx context.Context) (protocol.CachePolicy, error) {
	p := protocol.DefaultCachePolicy()
	err := a.Store.q(ctx).QueryRowContext(ctx, `SELECT enabled, max_bytes, min_free_bytes, background_bytes_per_sec FROM cache_policy WHERE singleton`).
		Scan(&p.Enabled, &p.MaxBytes, &p.MinFreeBytes, &p.BackgroundBytesPerSec)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return p, wrap("read default cache policy", err)
}

func (a *OperatorAdapter) PutCachePolicy(ctx context.Context, actorID string, p protocol.CachePolicy) error {
	return a.Store.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO cache_policy (enabled, max_bytes, min_free_bytes, background_bytes_per_sec) VALUES ($1, $2, $3, $4)
			ON CONFLICT (singleton) DO UPDATE SET enabled = $1, max_bytes = $2, min_free_bytes = $3, background_bytes_per_sec = $4`,
			p.Enabled, p.MaxBytes, p.MinFreeBytes, p.BackgroundBytesPerSec); err != nil {
			return wrap("save default cache policy", err)
		}
		return auditCache(ctx, tx, actorID, "", "policy", p)
	})
}

func (a *OperatorAdapter) GetNodeCache(ctx context.Context, nodeID string) (operatorapi.NodeCache, error) {
	s := a.Store
	value := operatorapi.NodeCache{NodeID: nodeID}
	var err error
	if value.Policy, err = s.nodeCachePolicy(ctx, nodeID); err != nil {
		return value, err
	}
	clearID := value.Policy.ClearID
	value.Policy.ClearID = ""
	var payload []byte
	o := &value.Override
	err = s.q(ctx).QueryRowContext(ctx, `
		SELECT c.enabled, c.max_bytes, c.min_free_bytes, c.background_bytes_per_sec, c.report, c.reported_at,
			CASE WHEN p.report IS NOT NULL THEN COALESCE(p.report->'features' ? 'managed-cache-v2',false) END
		FROM nodes n LEFT JOIN node_cache c ON c.node_id=n.id
		LEFT JOIN node_capability_reports p ON p.node_id=n.id WHERE n.id=$1`, nodeID).
		Scan(&o.Enabled, &o.MaxBytes, &o.MinFreeBytes, &o.BackgroundBytesPerSec, &payload, &value.ReportedAt, &value.Supported)
	if errors.Is(err, sql.ErrNoRows) {
		return value, nil
	}
	if err != nil {
		return value, wrap("read node cache", err)
	}
	var report protocol.CacheReport
	if payload != nil {
		if err := json.Unmarshal(payload, &report); err != nil {
			return value, wrap("decode cache report", err)
		}
	}
	value.ClearPending = clearID != "" && clearID != report.ClearedID
	if payload == nil {
		return value, nil
	}
	report.ClearedID = ""
	titles, err := s.cacheTitles(ctx, report.Files)
	if err != nil {
		return value, err
	}
	files := make([]operatorapi.CachedFile, len(report.Files))
	for i, file := range report.Files {
		files[i] = operatorapi.CachedFile{CacheEntry: file, Title: titles[file.Digest]}
	}
	value.Report = &operatorapi.CacheReport{CacheReport: report, Files: files}
	return value, nil
}

// cacheTitles names reported files after the library item whose original or
// video rendition they are.
func (s *Store) cacheTitles(ctx context.Context, files []protocol.CacheEntry) (map[string]string, error) {
	titles := make(map[string]string, len(files))
	if len(files) == 0 {
		return titles, nil
	}
	digests := make([]string, len(files))
	for i, file := range files {
		digests[i] = file.Digest
	}
	rows, err := s.q(ctx).QueryContext(ctx, `
		SELECT DISTINCT ON (f.digest) f.digest, m.title
		FROM (SELECT d AS digest, COALESCE(v.source_digest, d) AS source
			FROM unnest($1::text[]) d LEFT JOIN video_derivatives v ON v.rendition_digest = d) f
		JOIN asset_artifacts aa ON aa.artifact_digest = f.source
		JOIN media m ON m.asset_id = aa.asset_id
		ORDER BY f.digest, m.created_at, m.id`, digests)
	if err != nil {
		return nil, wrap("name cached files", err)
	}
	defer rows.Close()
	for rows.Next() {
		var digest, title string
		if err := rows.Scan(&digest, &title); err != nil {
			return nil, wrap("scan cached file name", err)
		}
		titles[digest] = title
	}
	return titles, wrap("iterate cached file names", rows.Err())
}

func (a *OperatorAdapter) PutNodeCache(ctx context.Context, actorID, nodeID string, o operatorapi.CacheOverride) error {
	return a.writeNodeCache(ctx, actorID, nodeID, "override", o, `
		INSERT INTO node_cache (node_id, enabled, max_bytes, min_free_bytes, background_bytes_per_sec)
		SELECT id, $2, $3, $4, $5 FROM nodes WHERE id = $1 AND credential_state <> 'revoked'
		ON CONFLICT (node_id) DO UPDATE SET enabled = EXCLUDED.enabled, max_bytes = EXCLUDED.max_bytes,
			min_free_bytes = EXCLUDED.min_free_bytes, background_bytes_per_sec = EXCLUDED.background_bytes_per_sec`,
		nodeID, o.Enabled, o.MaxBytes, o.MinFreeBytes, o.BackgroundBytesPerSec)
}

// ClearNodeCache stores a new clear request. The screen acts on it at its next
// sync, however long it has been away.
func (a *OperatorAdapter) ClearNodeCache(ctx context.Context, actorID, nodeID string) error {
	return a.writeNodeCache(ctx, actorID, nodeID, "clear", struct{}{}, `
		INSERT INTO node_cache (node_id, clear_id)
		SELECT id, gen_random_uuid() FROM nodes WHERE id = $1 AND credential_state <> 'revoked'
		ON CONFLICT (node_id) DO UPDATE SET clear_id = EXCLUDED.clear_id`, nodeID)
}

func (a *OperatorAdapter) writeNodeCache(ctx context.Context, actorID, nodeID, action string, detail any, query string, args ...any) error {
	return a.Store.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, query, args...)
		if postgresCode(err) == invalidTextRepresentation {
			return pkiNotFound()
		}
		if err != nil {
			return wrap("write node cache", err)
		}
		if n, err := result.RowsAffected(); err != nil {
			return wrap("write node cache", err)
		} else if n == 0 {
			return pkiNotFound()
		}
		return auditCache(ctx, tx, actorID, nodeID, action, detail)
	})
}

func auditCache(ctx context.Context, tx *sql.Tx, actorID, nodeID, action string, detail any) error {
	data, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id, actor_id, node_id, action, result, correlation_id)
		VALUES (gen_random_uuid(), nullif($1,'')::uuid, nullif($2,'')::uuid, $3, $4, gen_random_uuid()::text)`, actorID, nodeID, "cache."+action, data)
	return wrap("audit cache change", err)
}
