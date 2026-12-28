-- +cuelight Up
-- Fleet default for what screens save to disk. No row means the built-in default.
CREATE TABLE cache_policy (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  enabled boolean NOT NULL,
  max_bytes bigint NOT NULL CHECK (max_bytes > 0),
  min_free_bytes bigint NOT NULL CHECK (min_free_bytes >= 0),
  background_bytes_per_sec bigint NOT NULL CHECK (background_bytes_per_sec >= 0)
);

-- Per screen: the override (NULL follows the fleet default), the pending clear
-- and the last report. A screen whose player never reported has no report.
CREATE TABLE node_cache (
  node_id uuid PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  enabled boolean,
  max_bytes bigint CHECK (max_bytes > 0),
  min_free_bytes bigint CHECK (min_free_bytes >= 0),
  background_bytes_per_sec bigint CHECK (background_bytes_per_sec >= 0),
  clear_id uuid,
  report jsonb,
  reported_at timestamptz
);

-- Only an authenticated native mint can opt into the managed cache protocol.
ALTER TABLE app_tokens ADD COLUMN managed_cache boolean NOT NULL DEFAULT false;
ALTER TABLE app_asset_grants ADD COLUMN ready_files boolean NOT NULL DEFAULT false,
  DROP CONSTRAINT app_asset_grants_media_ids_check,
  ADD CONSTRAINT app_asset_scope CHECK (
    (ready_files AND cardinality(media_ids) = 0) OR
    (NOT ready_files AND cardinality(media_ids) BETWEEN 1 AND 1024)
  );
ALTER TABLE app_asset_manifests DROP CONSTRAINT app_asset_manifests_envelope_check,
  ADD CONSTRAINT app_asset_manifests_envelope_check CHECK (octet_length(envelope) BETWEEN 1 AND 1048576);

-- +cuelight Down
DELETE FROM app_asset_grants WHERE ready_files;
DELETE FROM app_asset_manifests WHERE octet_length(envelope) > 65536;
ALTER TABLE app_asset_manifests DROP CONSTRAINT app_asset_manifests_envelope_check,
  ADD CONSTRAINT app_asset_manifests_envelope_check CHECK (octet_length(envelope) BETWEEN 1 AND 65536);
ALTER TABLE app_asset_grants DROP CONSTRAINT app_asset_scope, DROP COLUMN ready_files,
  ADD CONSTRAINT app_asset_grants_media_ids_check CHECK (cardinality(media_ids) BETWEEN 1 AND 1024);
ALTER TABLE app_tokens DROP COLUMN managed_cache;
DROP TABLE node_cache;
DROP TABLE cache_policy;
