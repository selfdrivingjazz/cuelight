package store

import (
	"context"
	"encoding/json"
	"path"
	"strings"

	"github.com/selfdrivingjazz/cuelight/internal/control/media"
)

// Completion and catalog creation are separate facts. A completed upload can
// remain uncatalogued; a later import can reuse a previously uploaded asset.
func recordAssetImport(ctx context.Context, q queryer, uploadID, assetID, name, actor string) error {
	origin := media.ImportOrigin(ctx)
	if uploadID != "" {
		var raw []byte
		if err := q.QueryRowContext(ctx, `SELECT import_origin FROM uploads WHERE id=$1`, uploadID).Scan(&raw); err != nil {
			return err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &origin); err != nil {
				return err
			}
		}
	}
	if source := media.SafeSource(name); source != "" {
		name = source
	}
	filename := path.Base(strings.ReplaceAll(name, `\`, "/"))
	_, err := q.ExecContext(ctx, `INSERT INTO media_imports(entry_point,title,asset_id,upload_id,filename,source_url,size_bytes,digest,uploader_id,uploader,requester_id,requester,request_id,generation_ref)
 SELECT $1,$2,a.asset_id,nullif($3,'')::uuid,$2,nullif($4,''),r.size_bytes,r.digest,u.id,u.name,u.id,u.name,coalesce(nullif($5,'')::uuid,gen_random_uuid()),nullif($6,'')::uuid
 FROM asset_artifacts a JOIN artifacts r ON r.digest=a.artifact_digest JOIN actors u ON u.id=$7 WHERE a.asset_id=$8 AND a.role='original'`, origin.EntryPoint, filename, uploadID, origin.SourceURL, origin.RequestID, origin.GenerationRef, actor, assetID)
	return err
}

func (s *Store) RecordMediaImport(ctx context.Context, id, actor string) error {
	origin := media.ImportOrigin(ctx)
	var title, url, source string
	if err := s.q(ctx).QueryRowContext(ctx, `SELECT title,coalesce(url,''),source FROM media WHERE id=$1`, id).Scan(&title, &url, &source); err != nil {
		return err
	}
	if origin.SourceURL == "" {
		origin.SourceURL = media.SafeSource(url)
	}
	if origin.SourceURL == "" {
		origin.SourceURL = media.SafeSource(source)
	}
	_, err := s.q(ctx).ExecContext(ctx, `INSERT INTO media_imports(entry_point,title,media_id,asset_id,upload_id,filename,source_url,size_bytes,digest,uploader_id,uploader,requester_id,requester,request_id,generation_ref)
 SELECT $1,playback_label($2),m.id,m.asset_id,coalesce(i.upload_id,legacy.id),
 coalesce(i.filename,regexp_replace(playback_label(legacy.name),'^.*[/\\]','')),
 coalesce(nullif($3,''),i.source_url),r.size_bytes,r.digest,coalesce(i.uploader_id,v.id),coalesce(i.uploader,v.name),u.id,u.name,coalesce(nullif($4,'')::uuid,gen_random_uuid()),coalesce(nullif($5,'')::uuid,i.generation_ref)
 FROM media m JOIN actors u ON u.id=$6
 LEFT JOIN asset_artifacts a ON a.asset_id=m.asset_id AND a.role='original'
 LEFT JOIN artifacts r ON r.digest=a.artifact_digest
 LEFT JOIN media_imports i ON i.asset_id=m.asset_id AND i.media_id IS NULL
 LEFT JOIN uploads legacy ON i.id IS NULL AND legacy.state='complete' AND legacy.completed_asset_id=m.asset_id
 LEFT JOIN actors v ON v.id=legacy.created_by
 WHERE m.id=$7`, origin.EntryPoint, title, origin.SourceURL, origin.RequestID, origin.GenerationRef, actor, id)
	return err
}

// The Uploads view folds the upload into its catalog row when available;
// repeated imports of the same bytes are still distinct events.
func (s *Store) Imports(ctx context.Context, before int64) (json.RawMessage, error) {
	var data json.RawMessage
	err := s.q(ctx).QueryRowContext(ctx, `SELECT coalesce(jsonb_agg(jsonb_strip_nulls(to_jsonb(page))),'[]') FROM (
 SELECT i.id,i.imported_at AS "importedAt",i.entry_point AS "entryPoint",i.title,i.media_id AS "mediaId",i.asset_id AS "assetId",i.upload_id AS "uploadId",i.filename,i.source_url AS "sourceUrl",i.size_bytes AS size,i.digest,i.uploader,i.requester,i.generation_ref AS "generationRef",i.request_id AS "requestId"
 FROM media_imports i WHERE ($1::bigint=0 OR i.id<$1) AND (i.media_id IS NOT NULL OR NOT EXISTS(SELECT FROM media_imports m WHERE m.asset_id=i.asset_id AND m.media_id IS NOT NULL)) ORDER BY i.id DESC LIMIT 50) page`, before).Scan(&data)
	return data, err
}
