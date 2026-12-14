-- +cuelight Up
-- Reusable screen compositions: a logical canvas of named layers (zones).
-- Layers are stored in their authored form (media by media ID); assigning a
-- composition publishes a signed composition release resolving media to
-- original file artifacts.
CREATE TABLE compositions (
  id uuid PRIMARY KEY,
  name text NOT NULL UNIQUE CHECK (length(btrim(name)) > 0),
  description text NOT NULL DEFAULT '',
  width integer NOT NULL CHECK (width BETWEEN 1 AND 7680),
  height integer NOT NULL CHECK (height BETWEEN 1 AND 7680),
  layers jsonb NOT NULL CHECK (jsonb_typeof(layers) = 'array'),
  version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
  created_by uuid NOT NULL REFERENCES actors(id),
  updated_by uuid NOT NULL REFERENCES actors(id),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- Assignments keep the composition as audit; deleting a composition is
-- refused while a screen's current assignment or a profile references it.
ALTER TABLE assignments ADD COLUMN composition_id uuid REFERENCES compositions(id) ON DELETE SET NULL;
CREATE INDEX assignments_composition_idx ON assignments (composition_id) WHERE composition_id IS NOT NULL;

ALTER TABLE profile_screens ADD COLUMN composition_id uuid REFERENCES compositions(id) ON DELETE RESTRICT;
DO $$
DECLARE target text;
BEGIN
  FOR target IN
    SELECT conname FROM pg_constraint
    WHERE conrelid = 'profile_screens'::regclass AND contype = 'c'
      AND pg_get_constraintdef(oid) LIKE '%media_id IS NULL%playlist_id IS NULL%'
  LOOP
    EXECUTE format('ALTER TABLE profile_screens DROP CONSTRAINT %I', target);
  END LOOP;
END $$;
ALTER TABLE profile_screens ADD CONSTRAINT profile_screens_exactly_one_target
  CHECK (num_nonnulls(media_id, playlist_id, composition_id) = 1);
CREATE INDEX profile_screens_composition_idx ON profile_screens (composition_id) WHERE composition_id IS NOT NULL;

-- Placement feed revision: a node-local counter advanced by every placement
-- change and every assignment change. It is independent of assignment
-- generations and never changes the assignment ETag.
CREATE TABLE node_placement_state (
  node_id uuid PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0)
);

-- At most one placement per node and zone. A newer accepted placement
-- replaces the row, so a superseded placement can never reappear. Placements
-- are bound to the assignment that was current when they were accepted.
CREATE TABLE node_placements (
  id uuid PRIMARY KEY,
  node_id uuid NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  assignment_id uuid NOT NULL REFERENCES assignments(id) ON DELETE CASCADE,
  zone_id text NOT NULL CHECK (length(zone_id) BETWEEN 1 AND 64),
  kind text NOT NULL CHECK (kind IN ('text', 'web', 'media')),
  content jsonb NOT NULL CHECK (jsonb_typeof(content) = 'object'),
  artifact_digest text REFERENCES artifacts(digest),
  created_by uuid NOT NULL REFERENCES actors(id),
  token_id uuid REFERENCES admin_tokens(id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL,
  expires_at timestamptz NOT NULL,
  CHECK (expires_at > created_at),
  CHECK ((kind = 'media') = (artifact_digest IS NOT NULL)),
  UNIQUE (node_id, zone_id)
);
CREATE INDEX node_placements_artifact_idx ON node_placements (node_id, artifact_digest) WHERE artifact_digest IS NOT NULL;
CREATE INDEX node_placements_expiry_idx ON node_placements (expires_at);

-- Durable replay for placement mutations. The stored response is the
-- original result, so a retried POST returns its placement even after it was
-- superseded.
CREATE TABLE placement_idempotency_records (
  node_id uuid NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  actor_id uuid NOT NULL REFERENCES actors(id),
  key text NOT NULL,
  operation text NOT NULL,
  request_digest text NOT NULL,
  response jsonb,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (node_id, actor_id, key)
);
CREATE INDEX placement_idempotency_created_idx ON placement_idempotency_records (created_at);

-- A placement token is an admin token whose only scope is placement_write,
-- restricted by this grant to one node, some zones, some content kinds, a
-- maximum TTL, and an absolute expiry. Revoking the admin token revokes it.
CREATE TABLE placement_token_grants (
  token_id uuid PRIMARY KEY REFERENCES admin_tokens(id) ON DELETE CASCADE,
  node_id uuid NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  name text NOT NULL CHECK (length(btrim(name)) > 0),
  zone_ids text[] NOT NULL CHECK (cardinality(zone_ids) BETWEEN 1 AND 16),
  allowed_kinds text[] NOT NULL CHECK (cardinality(allowed_kinds) BETWEEN 1 AND 3
    AND allowed_kinds <@ ARRAY['text', 'web', 'media']),
  max_ttl_seconds integer NOT NULL CHECK (max_ttl_seconds BETWEEN 1 AND 604800),
  created_by uuid NOT NULL REFERENCES actors(id),
  created_at timestamptz NOT NULL,
  expires_at timestamptz NOT NULL,
  CHECK (expires_at > created_at)
);
CREATE INDEX placement_token_grants_node_idx ON placement_token_grants (node_id);

-- +cuelight Down
DROP TABLE placement_token_grants;
DROP TABLE placement_idempotency_records;
DROP TABLE node_placements;
DROP TABLE node_placement_state;
DROP INDEX profile_screens_composition_idx;
DELETE FROM profile_screens WHERE composition_id IS NOT NULL;
ALTER TABLE profile_screens DROP CONSTRAINT profile_screens_exactly_one_target;
ALTER TABLE profile_screens DROP COLUMN composition_id;
ALTER TABLE profile_screens ADD CONSTRAINT profile_screens_check CHECK ((media_id IS NULL) <> (playlist_id IS NULL));
DROP INDEX assignments_composition_idx;
ALTER TABLE assignments DROP COLUMN composition_id;
DROP TABLE compositions;
