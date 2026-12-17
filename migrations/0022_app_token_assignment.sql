-- +cuelight Up
-- Preserve running guides only when the token was minted during the active
-- assignment. A token from an earlier visit to the same app must stay dead.
ALTER TABLE app_tokens ADD COLUMN assignment_id uuid REFERENCES assignments(id) ON DELETE CASCADE;
UPDATE app_tokens t SET assignment_id = a.id
FROM assignments a JOIN nodes n ON n.id = a.node_id AND n.desired_generation = a.desired_generation
WHERE t.node_id = a.node_id AND t.media_id = a.media_id AND t.created_at >= a.created_at;
DELETE FROM app_tokens WHERE assignment_id IS NULL;
ALTER TABLE app_tokens ALTER COLUMN assignment_id SET NOT NULL;

-- +cuelight Down
ALTER TABLE app_tokens DROP COLUMN assignment_id;
