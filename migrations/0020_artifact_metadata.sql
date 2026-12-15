-- +cuelight Up
ALTER TABLE artifacts
  ADD COLUMN duration_seconds double precision CHECK (duration_seconds > 0 AND duration_seconds < 'Infinity'::double precision),
  ADD COLUMN width integer CHECK (width > 0),
  ADD COLUMN height integer CHECK (height > 0),
  ADD COLUMN video_codec text,
  ADD COLUMN audio_codec text;

-- +cuelight Down
ALTER TABLE artifacts
  DROP COLUMN duration_seconds,
  DROP COLUMN width,
  DROP COLUMN height,
  DROP COLUMN video_codec,
  DROP COLUMN audio_codec;
