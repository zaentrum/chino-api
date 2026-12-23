-- watched_history.show_asked, show_asked_at: on a show's mark alone (6.C28),
-- what the request that last wrote it asked for, and when. The same request
-- again within seconds is a retry after a lost answer and writes nothing
-- (shows.go). NULL on every other mark.
--
-- A chino-api from before this migration neither reads nor writes them.
BEGIN;

ALTER TABLE watched_history ADD COLUMN IF NOT EXISTS show_asked TEXT;
ALTER TABLE watched_history ADD COLUMN IF NOT EXISTS show_asked_at TIMESTAMPTZ;

COMMIT;
