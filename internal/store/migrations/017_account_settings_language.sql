-- The language an account chose for the apps (change 16.C24), a BCP 47 tag,
-- in the settings the account keeps on the server. NULL, which a person
-- without a row has too, is that nothing is chosen.
BEGIN;

ALTER TABLE account_settings
  ADD COLUMN IF NOT EXISTS language TEXT;

COMMIT;
