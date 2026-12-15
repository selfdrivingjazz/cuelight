-- +cuelight Up
ALTER TABLE actors ADD COLUMN mcp_issuer text, ADD COLUMN mcp_subject text,
  ADD UNIQUE (mcp_issuer, mcp_subject),
  ADD CHECK ((mcp_issuer IS NULL) = (mcp_subject IS NULL));

CREATE TABLE mcp_nonces (
  issuer text NOT NULL,
  nonce uuid NOT NULL,
  expires_at timestamptz NOT NULL,
  PRIMARY KEY (issuer, nonce)
);
CREATE INDEX mcp_nonces_expiry ON mcp_nonces(expires_at);

-- Content history is private and deliberately not part of audit results.
CREATE TABLE mcp_revisions (
  event_id uuid PRIMARY KEY REFERENCES audit_events(id),
  previous jsonb NOT NULL
);
CREATE INDEX audit_events_mcp_actor ON audit_events(actor_id, created_at DESC) WHERE action LIKE 'mcp.%';
CREATE INDEX audit_events_mcp_recent ON audit_events(created_at DESC) WHERE action LIKE 'mcp.%';

-- +cuelight Down
DROP INDEX audit_events_mcp_recent;
DROP INDEX audit_events_mcp_actor;
DROP TABLE mcp_revisions;
DROP TABLE mcp_nonces;
ALTER TABLE actors DROP COLUMN mcp_subject, DROP COLUMN mcp_issuer;
