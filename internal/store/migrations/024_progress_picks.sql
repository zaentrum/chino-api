-- 11.C56: the audio and the subtitles the viewer picked, kept with the resume
-- point and forgotten with it (store.Picks). NULL is no pick, and what every
-- row of before has.
--
-- The columns need the table to itself, and every save waits behind whoever
-- waits for that. So it is waited for 5 seconds at most, and not asked for
-- where the columns are there already.
BEGIN;

SET LOCAL lock_timeout = '5s';

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM information_schema.columns
                  WHERE table_schema = current_schema() AND table_name = 'playback_progress'
                    AND column_name = 'subtitle_pick') THEN
    ALTER TABLE playback_progress
      ADD COLUMN IF NOT EXISTS audio_pick    JSONB,
      ADD COLUMN IF NOT EXISTS subtitle_pick JSONB;
  END IF;
END $$;

COMMIT;
