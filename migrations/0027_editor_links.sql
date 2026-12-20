-- +cuelight Up
ALTER TABLE admin_tokens ADD COLUMN expires_at timestamptz,
  ADD CONSTRAINT editor_scope CHECK (
    CASE WHEN 'library_edit' = ANY(scopes) OR starts_with(prefix, 'cuelight_editor_') THEN
      scopes = ARRAY['library_edit'] AND starts_with(prefix, 'cuelight_editor_')
      AND expires_at IS NOT NULL AND expires_at > created_at
      AND expires_at <= created_at + interval '12 hours'
    ELSE true END);
CREATE INDEX editor_mints ON admin_tokens(actor_id, created_at) WHERE scopes = ARRAY['library_edit'];

-- +cuelight Down
DROP INDEX editor_mints;
DELETE FROM admin_tokens WHERE scopes = ARRAY['library_edit'];
ALTER TABLE admin_tokens DROP CONSTRAINT editor_scope, DROP COLUMN expires_at;
