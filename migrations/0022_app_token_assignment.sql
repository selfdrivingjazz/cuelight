-- +cuelight Up
-- Legacy issuance has no reliable generation. Wake each affected player once
-- to mint its own bound token. The signed release and its authorizations stay
-- the same; this is a refresh, not an operator change of content or overlays.
ALTER TABLE app_tokens ADD COLUMN IF NOT EXISTS assignment_id uuid REFERENCES assignments(id) ON DELETE CASCADE;
DO $$
DECLARE
  previous assignments%ROWTYPE;
  refreshed uuid;
BEGIN
  FOR previous IN
    SELECT a.* FROM assignments a
    JOIN nodes n ON n.id = a.node_id AND n.desired_generation = a.desired_generation
    JOIN media m ON m.id = a.media_id
    WHERE n.credential_state = 'active' AND m.app_access AND EXISTS (
      SELECT FROM app_tokens t WHERE t.node_id = a.node_id AND t.media_id = a.media_id
        AND t.assignment_id IS NULL AND t.expires_at > now()
    ) FOR UPDATE OF n
  LOOP
    refreshed := gen_random_uuid();
    INSERT INTO assignments (id, node_id, desired_generation, release_id, release_digest,
                             delivery_mode, created_by, remote_input, show_qr, media_id, playlist_id, composition_id)
    VALUES (refreshed, previous.node_id, previous.desired_generation + 1, previous.release_id, previous.release_digest,
            previous.delivery_mode, previous.created_by, previous.remote_input, previous.show_qr, previous.media_id,
            previous.playlist_id, previous.composition_id);
    UPDATE nodes SET desired_generation = previous.desired_generation + 1 WHERE id = previous.node_id;
    UPDATE node_placements SET assignment_id = refreshed WHERE assignment_id = previous.id;
    INSERT INTO node_placement_state (node_id, revision) VALUES (previous.node_id, 1)
      ON CONFLICT (node_id) DO UPDATE SET revision = node_placement_state.revision + 1;
  END LOOP;
END $$;
DELETE FROM app_tokens WHERE assignment_id IS NULL;
ALTER TABLE app_tokens ALTER COLUMN assignment_id SET NOT NULL;

-- +cuelight Down
ALTER TABLE app_tokens DROP COLUMN assignment_id;
