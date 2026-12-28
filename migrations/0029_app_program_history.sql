-- +cuelight Up
-- A programme need not be a library item. Never substitute the host app's
-- media ID or backfill programme rows from a schedule or a stale snapshot.
ALTER TABLE playback_intervals
  ALTER COLUMN media_id DROP NOT NULL,
  ADD COLUMN app_program boolean NOT NULL DEFAULT false,
  ADD COLUMN channel_id text,
  ADD COLUMN channel_label text,
  ADD COLUMN app_epoch uuid,
  ADD COLUMN gap_count integer NOT NULL DEFAULT 0,
  ADD COLUMN gap_duration interval NOT NULL DEFAULT interval '0',
  ADD CONSTRAINT direct_media_required CHECK (app_program OR media_id IS NOT NULL);

-- Apps can repeat a receipt across automatic programme changes. Only the
-- first playing observation can credit that signal to a requester.
ALTER TABLE node_program_state ADD COLUMN last_play_signal uuid;
CREATE INDEX screenshot_capture_digest ON screenshot_jobs(result_artifact_digest) WHERE result_artifact_digest IS NOT NULL;

-- Failed starts sort by the observed failure, without inventing a start.
CREATE INDEX playback_by_screen ON playback_intervals(node_id, coalesce(started_at,ended_at) DESC, id DESC);
CREATE INDEX playback_by_media ON playback_intervals(media_id, coalesce(started_at,ended_at) DESC, id DESC) WHERE media_id IS NOT NULL;
-- Date overlap is not a start-time predicate: a programme may have been
-- playing since yesterday. Keep the open end unbounded in the index so
-- ordinary last_seen heartbeats need not update either GiST index.
CREATE INDEX playback_screen_span ON playback_intervals USING gist
  (node_id, tstzrange(coalesce(started_at,ended_at),ended_at,'[]'));
CREATE INDEX playback_media_span ON playback_intervals USING gist
  (media_id, tstzrange(coalesce(started_at,ended_at),ended_at,'[]')) WHERE media_id IS NOT NULL;
DROP INDEX playback_screen;

-- +cuelight Down
-- Refuse a lossy downgrade once programme history exists.
DO $$ BEGIN
  IF EXISTS (SELECT FROM playback_intervals WHERE app_program) THEN
    RAISE EXCEPTION 'Cannot discard recorded app programme history';
  END IF;
END $$;
ALTER TABLE node_program_state DROP COLUMN last_play_signal;
DROP INDEX screenshot_capture_digest;
CREATE INDEX playback_screen ON playback_intervals(node_id,id DESC);
DROP INDEX playback_by_screen;
DROP INDEX playback_by_media;
DROP INDEX playback_screen_span;
DROP INDEX playback_media_span;
ALTER TABLE playback_intervals
  DROP CONSTRAINT direct_media_required,
  DROP COLUMN gap_duration,
  DROP COLUMN gap_count,
  DROP COLUMN app_epoch,
  DROP COLUMN channel_label,
  DROP COLUMN channel_id,
  DROP COLUMN app_program,
  ALTER COLUMN media_id SET NOT NULL;
