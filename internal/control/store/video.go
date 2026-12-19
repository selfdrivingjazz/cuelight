package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/selfdrivingjazz/cuelight/internal/control/media"
)

func linkOriginal(ctx context.Context, tx *sql.Tx, assetID string, source media.Artifact) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO asset_artifacts (asset_id, artifact_digest, role) VALUES ($1, $2, 'original')`, assetID, source.Digest)
	if err != nil {
		return wrap("link original asset", err)
	}
	if strings.HasPrefix(source.MediaType, "video/") {
		_, err = tx.ExecContext(ctx, `INSERT INTO video_derivatives (source_digest,profile) VALUES ($1,'poster'),($1,'720p'),($1,'1080p') ON CONFLICT DO NOTHING`, source.Digest)
	}
	return wrap("queue video derivatives", err)
}

// The lease outlives the encode timeout. A failed job yields to the rest of
// the queue, and a process restart needs no cleanup or in-memory job replay.
func (s *Store) ClaimVideoJob(ctx context.Context) (*media.VideoJob, error) {
	var job media.VideoJob
	a := &job.Source
	m := &a.Metadata
	err := s.q(ctx).QueryRowContext(ctx, `WITH candidate AS (
		SELECT d.source_digest,d.profile,r.size_bytes,r.media_type,r.duration_seconds,r.width,r.height,r.video_codec,r.audio_codec
		FROM video_derivatives d JOIN artifacts r ON r.digest=d.source_digest AND r.state='ready'
		WHERE d.available_at <= now()
		ORDER BY (d.profile='poster') DESC,(d.profile='720p') DESC,d.available_at,d.source_digest LIMIT 1 FOR UPDATE OF d SKIP LOCKED
	)
	UPDATE video_derivatives d SET available_at=now()+interval '1 hour' FROM candidate c
	WHERE d.source_digest=c.source_digest AND d.profile=c.profile
	RETURNING d.source_digest,d.profile,d.available_at,c.size_bytes,c.media_type,c.duration_seconds,c.width,c.height,
		COALESCE(c.video_codec,''),COALESCE(c.audio_codec,''),EXISTS(SELECT FROM media_thumbnails t WHERE t.source_digest=d.source_digest)`).Scan(
		&a.Digest, &job.Profile, &job.Lease, &a.Size, &a.MediaType, &m.DurationSeconds, &m.Width, &m.Height, &m.VideoCodec, &m.AudioCodec, &job.HasPoster)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrap("claim video derivative", err)
	}
	a.State = media.ArtifactReady
	return &job, nil
}

func (s *Store) FinishVideoJob(ctx context.Context, job media.VideoJob, result media.Artifact) error {
	return s.inTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Encoding may have taken minutes. Do not resurrect a withdrawn
		// source or a quarantined digest that the encoder reproduced.
		var ready bool
		if err := tx.QueryRowContext(ctx, `SELECT state='ready' FROM artifacts WHERE digest=$1 FOR SHARE`, job.Source.Digest).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			return media.ErrArtifactUnavailable
		}
		if result.Digest != "" {
			if err := s.upsertArtifact(ctx, tx, result, false); err != nil {
				return err
			}
			if job.Profile == "poster" {
				// Never replace an operator's poster, including one uploaded during extraction.
				if _, err := tx.ExecContext(ctx, `INSERT INTO media_thumbnails (source_digest,thumbnail_digest,width,height) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, job.Source.Digest, result.Digest, result.Metadata.Width, result.Metadata.Height); err != nil {
					return wrap("link video poster", err)
				}
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE video_derivatives SET available_at=NULL,
			rendition_digest=CASE WHEN profile <> 'poster' THEN NULLIF($4,'') END
			WHERE source_digest=$1 AND profile=$2 AND available_at=$3`, job.Source.Digest, job.Profile, job.Lease, result.Digest)
		if err != nil {
			return wrap("publish video derivative", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return media.ErrConflict
		}
		return nil
	})
}
