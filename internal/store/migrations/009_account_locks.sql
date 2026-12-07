-- The account lock: the code a person may guard their account with where
-- several accounts share a device, and the count of the wrong tries at it
-- (lock.go).
--
-- account_locks: one row for an account that has a code, by its subject: the
-- code's bcrypt hash, salted, never the code, and when it was set. An account
-- without a row has no code.
--
-- account_lock_tries: the wrong tries, by account and device (the app's
-- installation id, 32 hex digits): how many since the last right code, and,
-- once they are five, until when no try is taken. A row whose time is up
-- counts as none.
--
-- Both go with the rest of the person's data (DELETE /api/v1/me, and an
-- admin's deletion). user_id is text, as wide as a subject can be, as
-- deleted_accounts has it.
BEGIN;

CREATE TABLE IF NOT EXISTS account_locks (
  user_id   TEXT        PRIMARY KEY,
  code_hash TEXT        NOT NULL,
  set_at    timestamptz NOT NULL
);

CREATE TABLE IF NOT EXISTS account_lock_tries (
  user_id      TEXT        NOT NULL,
  device       TEXT        NOT NULL,
  tries        INTEGER     NOT NULL,
  locked_until timestamptz,
  PRIMARY KEY (user_id, device)
);

COMMIT;
