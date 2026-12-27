-- The playback settings an account keeps (change 16.C33), in the settings the
-- account keeps on the server: the languages of the audio and of the
-- subtitles, the two binge watching switches and the countdown. NULL, which a
-- person without a row has too, is that nothing is chosen, so that a choice
-- of false, off or the first countdown is told from none. No column has a
-- default, so a row written without them leaves them NULL.
BEGIN;

ALTER TABLE account_settings
  ADD COLUMN IF NOT EXISTS audio_language    TEXT,
  ADD COLUMN IF NOT EXISTS subtitle_language TEXT,
  ADD COLUMN IF NOT EXISTS auto_skip_intro   BOOLEAN,
  ADD COLUMN IF NOT EXISTS auto_play_next    BOOLEAN,
  ADD COLUMN IF NOT EXISTS countdown_seconds INTEGER;

COMMIT;
