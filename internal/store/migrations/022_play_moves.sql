-- play_sessions gains what moving a stream needs (14.C13; store, moves.go).
-- On the session a second device opens: which one it waits for (waits_for)
-- and until when (waits_until); of the take under way, when the first one
-- arrived (take_first_at), when the latest one that asks the old device did
-- (take_at) and the state the old one was in then (took_state); once it has
-- taken over, when (took_at) and at what position (took_position), which a
-- repeat of the take is answered with. On the session that was moved: to
-- which one (moved_to). All are NULL for a session that no move touched, and
-- for every one an earlier chino-api writes.
--
-- The columns need the table to itself, and every beat and play request waits
-- behind whoever waits for that. So it is waited for 5 seconds at most, as a
-- dump may hold it for longer: the start then fails, and the next one tries
-- again.
BEGIN;

SET LOCAL lock_timeout = '5s';

ALTER TABLE play_sessions
  ADD COLUMN IF NOT EXISTS waits_for     VARCHAR(32),
  ADD COLUMN IF NOT EXISTS waits_until   TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS take_first_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS take_at       TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS took_at       TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS took_position INTEGER,
  ADD COLUMN IF NOT EXISTS took_state    VARCHAR(8) CHECK (took_state IN ('playing', 'paused')),
  ADD COLUMN IF NOT EXISTS moved_to      VARCHAR(32);

COMMIT;
