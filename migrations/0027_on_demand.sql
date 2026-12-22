-- +cuelight Up
-- Choice is independent of delivery: a tune inside a running app does not
-- republish its assignment. Fences stay valid across every generation writer,
-- including the operator's database recovery workflow.
ALTER TABLE nodes ADD COLUMN choice_revision bigint NOT NULL DEFAULT 0;
UPDATE nodes SET choice_revision=desired_generation WHERE desired_generation>0;
CREATE FUNCTION assignment_choice() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.choice_revision := greatest(OLD.choice_revision + 1, NEW.desired_generation);
  RETURN NEW;
END;
$$;
CREATE TRIGGER assignment_choice BEFORE UPDATE OF desired_generation ON nodes
FOR EACH ROW WHEN (NEW.desired_generation IS DISTINCT FROM OLD.desired_generation)
EXECUTE FUNCTION assignment_choice();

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
  adopted boolean NOT NULL DEFAULT false,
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
  temporary boolean NOT NULL, resumed boolean NOT NULL DEFAULT false, stop_reason text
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
CREATE INDEX playback_screen ON playback_intervals(node_id,id DESC);

-- Called in the restore transaction after advancing the node past its live
-- generation high-water mark. A republish isn't evidence of further playback.
CREATE FUNCTION rebind_playback(old_assignment uuid, new_assignment uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (
    SELECT FROM assignments old JOIN assignments fresh ON fresh.node_id=old.node_id
    JOIN nodes n ON n.id=fresh.node_id AND n.desired_generation=fresh.desired_generation
    WHERE old.id=old_assignment AND fresh.id=new_assignment
      AND old.desired_generation<fresh.desired_generation
      AND old.release_id=fresh.release_id AND old.media_id IS NOT DISTINCT FROM fresh.media_id
  ) THEN
    RAISE EXCEPTION 'Invalid playback republish';
  END IF;
  INSERT INTO playback_requests(assignment_id,node_id,media_id,title,actor_id,requester,route,request_id,requested_at,temporary,resumed)
  SELECT new_assignment,node_id,media_id,title,actor_id,requester,route,request_id,requested_at,temporary,resumed
  FROM playback_requests WHERE assignment_id=old_assignment;
  UPDATE playback_requests SET stop_reason='republished' WHERE assignment_id=old_assignment;
  UPDATE node_overrides SET assignment_id=new_assignment WHERE assignment_id=old_assignment;
  UPDATE playback_intervals SET ended_at=last_seen, outcome='unknown', stop_reason='republished'
  WHERE ended_at IS NULL AND node_id=(SELECT node_id FROM assignments WHERE id=old_assignment);
END $$;

CREATE INDEX completed_asset_upload ON uploads(completed_asset_id) WHERE state='complete';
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
DROP TRIGGER assignment_choice ON nodes;
DROP FUNCTION assignment_choice();
ALTER TABLE nodes DROP COLUMN choice_revision;
DROP TABLE media_imports;
ALTER TABLE uploads DROP COLUMN import_origin;
DROP INDEX completed_asset_upload;
DROP FUNCTION rebind_playback(uuid,uuid);
DROP TABLE playback_intervals;
DROP TABLE playback_requests;
DROP TABLE node_overrides;
DROP FUNCTION playback_label(text);
