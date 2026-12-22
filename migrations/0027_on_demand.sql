-- +cuelight Up
-- The current assignment is always player-facing. Only this row distinguishes
-- an interruption from the screen's normal assignment. The base stays pinned.
CREATE TABLE node_overrides (
  node_id uuid PRIMARY KEY REFERENCES nodes(id),
  assignment_id uuid NOT NULL UNIQUE REFERENCES assignments(id),
  media_id uuid NOT NULL REFERENCES media(id),
  base_id uuid NOT NULL REFERENCES assignments(id),
  base_media uuid REFERENCES media(id),
  base_playlist uuid REFERENCES playlists(id),
  base_composition uuid REFERENCES compositions(id),
  policy text NOT NULL CHECK (policy IN ('until_cleared','for_seconds','until_time','until_end')),
  deadline timestamptz,
  duration_seconds double precision,
  resume_label text,
  CHECK (assignment_id <> base_id)
);
CREATE INDEX override_expiry ON node_overrides(deadline) WHERE deadline IS NOT NULL;

-- Snapshot attribution independently of mutable catalog and actor names.
-- Titles and return labels can contain a URL, not just the source field.
CREATE FUNCTION playback_label(label text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT regexp_replace(regexp_replace(label,
    '(https?://)[^/[:space:]]*@', '\1', 'gi'),
    '(https?://[^?#[:space:]]*)[?#][^[:space:]]*', '\1', 'gi')
$$;
CREATE TABLE playback_requests (
  assignment_id uuid PRIMARY KEY REFERENCES assignments(id),
  node_id uuid NOT NULL, media_id uuid, title text, actor_id uuid, requester text,
  route text NOT NULL, request_id uuid NOT NULL DEFAULT gen_random_uuid(),
  requested_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  temporary boolean NOT NULL, stop_reason text
);
CREATE INDEX play_rate ON playback_requests(requested_at) WHERE temporary;
CREATE TABLE playback_intervals (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  assignment_id uuid NOT NULL REFERENCES assignments(id),
  node_id uuid NOT NULL, screen text NOT NULL, generation bigint NOT NULL,
  media_id uuid NOT NULL, title text, actor_id uuid, requester text, route text, request_id uuid,
  started_at timestamptz, last_seen timestamptz NOT NULL, ended_at timestamptz,
  outcome text NOT NULL CHECK (outcome IN ('playing','played','unknown','failed')),
  stop_reason text
);
CREATE UNIQUE INDEX playback_active ON playback_intervals(node_id) WHERE ended_at IS NULL;
CREATE UNIQUE INDEX playback_failure ON playback_intervals(assignment_id) WHERE outcome='failed';
CREATE INDEX playback_screen ON playback_intervals(node_id,id DESC);

ALTER TABLE uploads ADD COLUMN import_origin jsonb;
CREATE TABLE media_imports (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  imported_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  entry_point text NOT NULL, title text NOT NULL, media_id uuid, asset_id uuid, upload_id uuid,
  filename text, source_url text, size_bytes bigint, digest text,
  uploader_id uuid, uploader text, requester_id uuid NOT NULL, requester text NOT NULL,
  request_id uuid NOT NULL DEFAULT gen_random_uuid(), generation_ref uuid
);
CREATE INDEX media_imports_asset ON media_imports(asset_id);
CREATE INDEX media_imports_media ON media_imports(media_id);

-- +cuelight Down
DROP TABLE media_imports;
ALTER TABLE uploads DROP COLUMN import_origin;
DROP TABLE playback_intervals;
DROP TABLE playback_requests;
DROP TABLE node_overrides;
DROP FUNCTION playback_label(text);
