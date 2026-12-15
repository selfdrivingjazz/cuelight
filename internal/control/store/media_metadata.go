package store

import (
	"context"

	"github.com/selfdrivingjazz/cuelight/internal/control/media"
)

// ArtifactsMissingDuration pages through ready audio/video assets in digest order.
// A digest shared by several library items is probed just once per pass.
func (s *Store) ArtifactsMissingDuration(ctx context.Context, after string, limit int) ([]media.Artifact, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `
		SELECT digest, media_type FROM artifacts r
		WHERE r.digest > $1 AND r.state = 'ready' AND r.duration_seconds IS NULL
		  AND (r.media_type LIKE 'video/%' OR r.media_type LIKE 'audio/%')
		  AND EXISTS (SELECT 1 FROM asset_artifacts aa WHERE aa.artifact_digest = r.digest AND aa.role = 'original')
		ORDER BY digest LIMIT $2`, after, limit)
	if err != nil {
		return nil, wrap("list artifacts missing duration", err)
	}
	defer rows.Close()
	var artifacts []media.Artifact
	for rows.Next() {
		var artifact media.Artifact
		if err := rows.Scan(&artifact.Digest, &artifact.MediaType); err != nil {
			return nil, wrap("read artifact missing duration", err)
		}
		artifacts = append(artifacts, artifact)
	}
	return artifacts, wrap("iterate artifacts missing duration", rows.Err())
}

func (s *Store) SaveArtifactMetadata(ctx context.Context, digest string, metadata media.FileMetadata) error {
	return saveArtifactMetadata(ctx, s.q(ctx), digest, "", metadata)
}

// The first known value wins. Re-uploading a digest on a host with no probe,
// or backfilling a partially understood file, must not erase known metadata.
func saveArtifactMetadata(ctx context.Context, q queryer, digest string, state media.ArtifactState, metadata media.FileMetadata) error {
	_, err := q.ExecContext(ctx, `UPDATE artifacts SET state = COALESCE(NULLIF($2, ''), state),
		duration_seconds = COALESCE(duration_seconds, $3), width = COALESCE(width, $4), height = COALESCE(height, $5),
		video_codec = COALESCE(video_codec, NULLIF($6, '')), audio_codec = COALESCE(audio_codec, NULLIF($7, ''))
		WHERE digest = $1`, digest, state, metadata.DurationSeconds, metadata.Width, metadata.Height,
		metadata.VideoCodec, metadata.AudioCodec)
	return wrap("save artifact metadata", err)
}
