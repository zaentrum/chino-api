-- own_deletions: the id of each account whose person asked for its deletion
-- (DELETE /api/v1/me), kept from before portal-api is asked to delete the
-- account until the account's rows are deleted, or it is known that the
-- account stays. It is committed by itself, so that a commit of the rows'
-- deletion that fails, or a chino-api that stops, leaves it here: chino-api
-- then asks portal-api whether the account is gone, and deletes the rows
-- once it is (own_deletions.go).
--
-- A row says that a deletion was asked for, never that the account is gone.
-- user_id is the account's subject, as in deleted_accounts, and nothing else
-- of the person is here. deletion is the deletion's own value, a new one each
-- time the person asks. try_after is when the row may next be taken: whoever
-- takes it, the request itself or a later try of one of the replicas, moves
-- it past its own end first.
--
-- A chino-api from before this migration neither reads nor writes the table.
BEGIN;

CREATE TABLE IF NOT EXISTS own_deletions (
  user_id   TEXT        PRIMARY KEY,
  deletion  VARCHAR(64) NOT NULL,
  begun_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  try_after TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_own_deletions_try_after
  ON own_deletions (try_after);

COMMIT;
