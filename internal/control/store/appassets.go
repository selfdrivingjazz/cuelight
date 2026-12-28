package store

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

// AppAssets uses the same publisher as the releases it authenticates.
type AppAssets struct {
	*Store
	KeyID           string
	Publisher       ed25519.PrivateKey
	ProtocolVersion string
}

func auditAssets(ctx context.Context, tx *sql.Tx, actor, node, action string, result any) error {
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id,actor_id,node_id,action,result,correlation_id)
 VALUES(gen_random_uuid(),nullif($1,'')::uuid,nullif($2,'')::uuid,$3,$4,gen_random_uuid()::text)`, actor, node, "app_assets."+action, data)
	return err
}

func (s AppAssets) CreateAssetGrant(ctx context.Context, actor string, scope appaccess.AssetScope, hash []byte) (string, error) {
	var id string
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var url string
		err := tx.QueryRowContext(ctx, `SELECT url FROM media WHERE id=$1 AND app_access FOR SHARE`, scope.AppMediaID).Scan(&url)
		if errors.Is(err, sql.ErrNoRows) {
			return appaccess.ErrInvalid
		}
		if err != nil {
			return err
		}
		origin, err := appassets.Origin(url)
		if err != nil || scope.AppOrigin != origin {
			return appaccess.ErrInvalid
		}
		files, err := assetFiles(ctx, tx, scope.MediaIDs, nil, "")
		if err != nil {
			return err
		}
		if len(files) != len(scope.MediaIDs) {
			return appaccess.ErrInvalid
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO app_asset_grants(app_media_id,app_origin,app_url,deployment_id,media_ids,token_hash,created_by,ready_files)
 VALUES($1,$2,$3,$4,COALESCE($5::text[]::uuid[],'{}'),$6,$7,$8) ON CONFLICT(app_media_id) DO NOTHING RETURNING id::text`, scope.AppMediaID, origin, url, scope.DeploymentID, scope.MediaIDs, hash, actor, scope.ReadyFiles).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return appaccess.ErrAssetGrantExists
		}
		if err != nil {
			return err
		}
		return auditAssets(ctx, tx, actor, "", "grant", appaccess.AssetGrant{ID: id, AssetScope: scope})
	})
	return id, err
}

func (s AppAssets) AssetGrants(ctx context.Context) ([]appaccess.AssetGrant, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT id::text,app_media_id::text,app_origin,deployment_id::text,array_to_json(media_ids),ready_files FROM app_asset_grants ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []appaccess.AssetGrant{}
	for rows.Next() {
		var g appaccess.AssetGrant
		var ids []byte
		if err := rows.Scan(&g.ID, &g.AppMediaID, &g.AppOrigin, &g.DeploymentID, &ids, &g.ReadyFiles); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(ids, &g.MediaIDs); err != nil {
			return nil, err
		}
		items = append(items, g)
	}
	return items, rows.Err()
}

func (s AppAssets) RevokeAssetGrant(ctx context.Context, actor, id string) error {
	return s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM app_asset_grants WHERE id=$1`, id)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil || count == 0 {
			return err
		}
		return auditAssets(ctx, tx, actor, "", "revoke", map[string]string{"id": id})
	})
}

// Grants authorize authored IDs, never arbitrary CAS digests. Resolve the
// selected bytes again on every poll. An unversioned nomination means only
// the original, even if it is too large and a smaller rendition exists.
func assetFiles(ctx context.Context, tx *sql.Tx, ids, digests []string, grant string) (map[string]appassets.Asset, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.id::text,f.digest,f.size_bytes,f.media_type
 FROM unnest($1::text[], $4::text[]) AS requested(id,sha)
 JOIN media m ON m.id=requested.id::uuid AND m.kind='file'
 JOIN asset_artifacts aa ON aa.asset_id=m.asset_id AND aa.role='original'
 JOIN artifacts src ON src.digest=aa.artifact_digest AND src.state='ready'
 CROSS JOIN LATERAL (
   SELECT src.digest
   UNION ALL
   SELECT d.rendition_digest FROM video_derivatives d
   WHERE d.source_digest=src.digest AND d.rendition_digest<>src.digest
 ) choice
 JOIN artifacts f ON f.digest=choice.digest AND f.state='ready'
 WHERE (($3='' AND f.size_bytes<=$2) OR (f.digest=COALESCE(NULLIF(requested.sha,''),src.digest)
   AND EXISTS(SELECT FROM app_asset_grants g WHERE g.id=nullif($3,'')::uuid
     AND (g.ready_files OR (m.id=ANY(g.media_ids) AND f.size_bytes<=$2)))))
 AND (f.digest=src.digest OR f.media_type='video/mp4')
 AND NOT EXISTS(SELECT FROM screenshot_jobs j WHERE j.result_artifact_digest IN (src.digest,f.digest))
 AND NOT EXISTS(SELECT FROM media w WHERE w.thumbnail_source='node' AND w.thumbnail_digest IN (src.digest,f.digest))
 FOR SHARE OF m,aa,src,f`, ids, appassets.MaxAssetBytes, grant, digests)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(map[string]appassets.Asset, len(ids))
	for rows.Next() {
		var a appassets.Asset
		if err := rows.Scan(&a.ID, &a.SHA256, &a.Bytes, &a.MIME); err != nil {
			return nil, err
		}
		if appassets.AllowedMIME(a.MIME) {
			files[a.ID] = a
		}
	}
	return files, rows.Err()
}

// Both paths require the same live binding. The deployment is an opaque
// operator mapping to one exact URL, not a parameter inferred from that URL.
const assetBinding = ` FROM app_tokens t
 JOIN nodes n ON n.id=t.node_id AND n.credential_state='active' AND n.event_epoch=t.event_epoch
 JOIN assignments a ON a.id=t.assignment_id AND a.node_id=n.id AND a.desired_generation=n.desired_generation AND a.media_id=t.media_id
 JOIN releases r ON r.id=a.release_id AND ` + signedAppSQL + `
 JOIN media m ON m.id=a.media_id AND m.app_access AND m.url=r.payload#>>'{presentation,web,url}'
 JOIN app_asset_grants g ON g.app_media_id=m.id AND g.app_url=m.url AND (NOT g.ready_files OR t.managed_cache) `

func (s AppAssets) signedApp(ctx context.Context, tx *sql.Tx, id, origin string) (bool, error) {
	e, err := s.releaseEnvelope(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if release.Verify(e, s.KeyID, s.Publisher.Public().(ed25519.PublicKey), s.ProtocolVersion) != nil {
		return false, nil
	}
	web, ok := e.Payload.WebPresentation()
	if !ok || !web.AppAccess {
		return false, nil
	}
	actual, err := appassets.Origin(web.URL)
	return err == nil && actual == origin, nil
}

// AssetLaunch authorizes the native bridge before the backend can publish
// its first nomination. It grants no byte access by itself.
func (s AppAssets) AssetLaunch(ctx context.Context, token []byte) (bool, bool, error) {
	var enabled, managed bool
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var releaseID, origin string
		err := tx.QueryRowContext(ctx, `SELECT a.release_id::text,g.app_origin,g.ready_files`+assetBinding+`
 WHERE t.token_hash=$1 AND t.expires_at>clock_timestamp()
 FOR SHARE OF n,g,t,m,r`, token).Scan(&releaseID, &origin, &managed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		enabled, err = s.signedApp(ctx, tx, releaseID, origin)
		return err
	})
	return enabled, enabled && managed, err
}

// Lock the assignment before allocating a revision. A delayed nomination can
// neither follow a reassignment nor overwrite a newer revision out of order.
func (s AppAssets) NominateAssets(ctx context.Context, backend, app []byte, input appaccess.Nomination) error {
	return s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var grant, releaseID string
		var expires time.Time
		m := appassets.Manifest{V: 1}
		err := tx.QueryRowContext(ctx, `SELECT g.id::text,n.id::text,n.event_epoch::text,n.desired_generation,a.release_id::text,a.release_digest,g.app_origin,t.expires_at`+assetBinding+`
 WHERE g.token_hash=$1 AND t.token_hash=$2 AND g.deployment_id=$3 AND t.expires_at>clock_timestamp()
 AND g.ready_files=$4
 FOR UPDATE OF n FOR SHARE OF g,t,m,r`, backend, app, input.DeploymentID, input.Managed).Scan(&grant, &m.Node, &m.CredentialEpoch, &m.Generation, &releaseID, &m.ReleaseDigest, &m.AppOrigin, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return appaccess.ErrUnauthorized
		}
		if err != nil {
			return err
		}
		if ok, err := s.signedApp(ctx, tx, releaseID, m.AppOrigin); err != nil {
			return err
		} else if !ok {
			return appaccess.ErrForbidden
		}
		if input.Managed {
			m.V = 2
		}
		// Withdrawal must remain possible while saving is disabled.
		if input.Managed && len(input.Assets) != 0 {
			if ok, err := s.CacheAllowed(ctx, m.Node, 2*time.Minute); err != nil {
				return err
			} else if !ok {
				return appaccess.ErrForbidden
			}
		}
		ids, digests := make([]string, len(input.Assets)), make([]string, len(input.Assets))
		for i, a := range input.Assets {
			ids[i], digests[i] = a.ID, a.SHA256
		}
		files, err := assetFiles(ctx, tx, ids, digests, grant)
		if err != nil {
			return err
		}
		m.Assets = make([]appassets.Asset, 0, len(files))
		for _, a := range input.Assets {
			if file, ok := files[a.ID]; ok {
				file.Priority = *a.Priority
				file.Streaming = a.Streaming
				m.Assets = append(m.Assets, file)
			}
		}
		if !input.Managed {
			m.Assets = budgetAssets(m.Assets)
		}
		// Recheck expiration after body upload and all lock waits. Browser
		// credentials cannot nominate or consume these files.
		err = tx.QueryRowContext(ctx, `SELECT nextval('app_asset_revision'),clock_timestamp() FROM node_credentials
 WHERE node_id=$1 AND revoked_at IS NULL AND not_after>clock_timestamp() LIMIT 1 FOR SHARE`, m.Node).Scan(&m.Revision, &m.IssuedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return appaccess.ErrUnauthorized
		}
		if err != nil {
			return err
		}
		if !expires.After(m.IssuedAt) {
			return appaccess.ErrUnauthorized
		}
		m.IssuedAt = m.IssuedAt.UTC().Truncate(time.Second)
		m.ExpiresAt = m.IssuedAt.Add(appassets.MaxLifetime)
		if expires.Before(m.ExpiresAt) {
			m.ExpiresAt = expires.UTC()
		}
		e, err := appassets.Sign(m, s.KeyID, s.Publisher)
		if err != nil {
			return err
		}
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO app_asset_manifests(node_id,grant_id,app_token_hash,revision,envelope) VALUES($1,$2,$3,$4,$5)
 ON CONFLICT(node_id) DO UPDATE SET grant_id=excluded.grant_id,app_token_hash=excluded.app_token_hash,
 revision=excluded.revision,envelope=excluded.envelope`, m.Node, grant, app, m.Revision, data)
		if err != nil {
			return err
		}
		return auditAssets(ctx, tx, "", m.Node, "nominate", map[string]any{"grantId": grant, "deploymentId": input.DeploymentID, "generation": m.Generation, "revision": m.Revision, "requested": len(ids), "accepted": len(m.Assets)})
	})
}

func budgetAssets(files []appassets.Asset) []appassets.Asset {
	slices.SortStableFunc(files, func(a, b appassets.Asset) int { return a.Priority - b.Priority })
	seen := make(map[string]bool, len(files))
	remaining := int64(appassets.MaxPrefetchBytes)
	out := files[:0]
	for _, file := range files {
		if !seen[file.SHA256] {
			if file.Bytes > remaining {
				continue
			}
			remaining -= file.Bytes
			seen[file.SHA256] = true
		}
		out = append(out, file)
	}
	return out
}

// Return no authority on stale, withdrawn, or corrupt snapshots. A transient
// database error instead fails the poll; the player can retain its last lease.
func (s AppAssets) CurrentAssets(ctx context.Context, node, serial string) (*appassets.Envelope, error) {
	var result *appassets.Envelope
	err := s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var data []byte
		var grant, epoch, releaseID, digest, origin string
		var generation, revision int64
		var credentialsUntil time.Time
		err := tx.QueryRowContext(ctx, `SELECT x.envelope,g.id::text,n.event_epoch::text,n.desired_generation,a.release_id::text,a.release_digest,g.app_origin,x.revision,least(c.not_after,t.expires_at)`+assetBinding+`
 JOIN app_asset_manifests x ON x.node_id=n.id AND x.grant_id=g.id AND x.app_token_hash=t.token_hash
 JOIN node_credentials c ON c.node_id=n.id AND c.serial=$2 AND c.revoked_at IS NULL
 WHERE n.id=$1 AND c.not_after>clock_timestamp() AND t.expires_at>clock_timestamp()
 FOR SHARE OF n,g,t,m,r,c,x`, node, serial).Scan(&data, &grant, &epoch, &generation, &releaseID, &digest, &origin, &revision, &credentialsUntil)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		e, err := appassets.Decode(bytes.NewReader(data))
		m := e.Manifest
		if err != nil || m.Node != node || m.CredentialEpoch != epoch || m.Generation != generation || m.ReleaseDigest != digest || m.AppOrigin != origin || m.Revision != revision || appassets.Verify(e, s.KeyID, s.Publisher.Public().(ed25519.PublicKey), time.Now()) != nil {
			return nil
		}
		if ok, err := s.signedApp(ctx, tx, releaseID, origin); err != nil || !ok {
			return err
		}
		// Turning off writes isn't revocation. Let already-authorized reads
		// finish, even if the policy report is delayed by a network outage.
		ids, digests := make([]string, len(m.Assets)), make([]string, len(m.Assets))
		for i, file := range m.Assets {
			ids[i], digests[i] = file.ID, file.SHA256
		}
		files, err := assetFiles(ctx, tx, ids, digests, grant)
		if err != nil {
			return err
		}
		for _, a := range m.Assets {
			file := files[a.ID]
			file.Priority = a.Priority
			file.Streaming = a.Streaming
			if file != a {
				return nil
			}
		}
		// Media locks may outlive either credential or the signed lease.
		if now := time.Now(); now.Before(credentialsUntil) && now.Before(m.ExpiresAt) {
			result = &e
		}
		return nil
	})
	return result, err
}
