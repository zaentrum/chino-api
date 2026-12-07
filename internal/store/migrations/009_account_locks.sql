-- The account lock: the code a person may guard their account with where
-- several accounts share a device, and the counts of the wrong tries at it
-- (lock.go).
--
-- account_locks: one row for an account that has a code, by its subject: the
-- code's bcrypt hash, salted, never the code, and when it was set. An account
-- without a row has no code. locked_until: until when no try is taken from
-- any of the account's devices, once the wrong tries of all of them are ten.
--
-- account_lock_tries: the wrong tries, by account and device (the app's
-- installation id, 32 hex digits): how many, and when the last was. A count
-- ends 15 minutes after its last wrong try: its row counts as none from then
-- and is deleted by the next try, of any account, which finds the rows that
-- ended by tried_at. Five wrong tries of a device take no further try from
-- it until its count ends.
--
-- Both go with the rest of the person's data (DELETE /api/v1/me, and an
-- admin's deletion). user_id is text, as wide as a subject can be, as
-- deleted_accounts has it.
BEGIN;

CREATE TABLE IF NOT EXISTS account_locks (
  user_id      TEXT        PRIMARY KEY,
  code_hash    TEXT        NOT NULL,
  set_at       timestamptz NOT NULL,
  locked_until timestamptz
);

CREATE TABLE IF NOT EXISTS account_lock_tries (
  user_id  TEXT        NOT NULL,
  device   TEXT        NOT NULL,
  tries    INTEGER     NOT NULL,
  tried_at timestamptz NOT NULL,
  PRIMARY KEY (user_id, device)
);

CREATE INDEX IF NOT EXISTS idx_account_lock_tries_tried_at
  ON account_lock_tries (tried_at);

COMMIT;
