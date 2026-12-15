-- +cuelight Up
CREATE TABLE browser_media_tokens (
  token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
  credential_id uuid NOT NULL REFERENCES browser_node_credentials(id) ON DELETE CASCADE,
  expires_at timestamptz NOT NULL
);
CREATE INDEX browser_media_tokens_credential_idx ON browser_media_tokens (credential_id, expires_at DESC);

-- +cuelight Down
DROP TABLE browser_media_tokens;
