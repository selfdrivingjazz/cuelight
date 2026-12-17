-- +cuelight Up
-- Bind nomination credentials even across recovery at the same generation.
ALTER TABLE app_tokens ADD COLUMN event_epoch uuid;
UPDATE app_tokens t SET event_epoch=n.event_epoch FROM nodes n WHERE n.id=t.node_id;

-- One deployment per published app URL. A replacement requires withdrawal
-- first; a newly issued grant never inherits the previous grant's authority.
CREATE TABLE app_asset_grants (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  app_media_id uuid NOT NULL UNIQUE REFERENCES media(id) ON DELETE CASCADE,
  app_origin text NOT NULL,
  app_url text NOT NULL,
  deployment_id uuid NOT NULL,
  media_ids uuid[] NOT NULL CHECK (cardinality(media_ids) BETWEEN 1 AND 1024),
  token_hash bytea NOT NULL UNIQUE,
  created_by uuid NOT NULL REFERENCES actors(id),
  created_at timestamptz NOT NULL DEFAULT now()
);

-- Never reset the revision when a grant or the nominating app token goes away.
CREATE SEQUENCE app_asset_revision;
CREATE TABLE app_asset_manifests (
  node_id uuid PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  grant_id uuid NOT NULL REFERENCES app_asset_grants(id) ON DELETE CASCADE,
  app_token_hash bytea NOT NULL REFERENCES app_tokens(token_hash) ON DELETE CASCADE,
  revision bigint NOT NULL CHECK (revision > 0),
  envelope bytea NOT NULL CHECK (octet_length(envelope) BETWEEN 1 AND 65536)
);
CREATE INDEX app_asset_manifest_grant ON app_asset_manifests(grant_id);
CREATE INDEX app_asset_manifest_token ON app_asset_manifests(app_token_hash);

-- +cuelight Down
DROP TABLE app_asset_manifests;
DROP SEQUENCE app_asset_revision;
DROP TABLE app_asset_grants;
ALTER TABLE app_tokens DROP COLUMN event_epoch;
