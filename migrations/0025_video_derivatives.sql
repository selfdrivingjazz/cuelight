-- +cuelight Up
-- One job per source, not per upload or authored item. Successful jobs keep
-- their binding and leave the due index. Posters use media_thumbnails.
CREATE TABLE video_derivatives (
  source_digest text NOT NULL REFERENCES artifacts(digest),
  profile text NOT NULL CHECK (profile IN ('poster', '720p', '1080p')),
  available_at timestamptz DEFAULT now(),
  rendition_digest text REFERENCES artifacts(digest),
  PRIMARY KEY (source_digest, profile),
  CHECK (rendition_digest IS NULL OR (available_at IS NULL AND profile <> 'poster'))
);
CREATE INDEX video_derivatives_due ON video_derivatives (available_at) WHERE available_at IS NOT NULL;

INSERT INTO video_derivatives (source_digest, profile)
SELECT DISTINCT r.digest, p.profile FROM artifacts r
JOIN asset_artifacts aa ON aa.artifact_digest = r.digest AND aa.role = 'original'
CROSS JOIN (VALUES ('poster'), ('720p'), ('1080p')) p(profile)
WHERE r.media_type LIKE 'video/%';

-- +cuelight Down
DROP TABLE video_derivatives;
