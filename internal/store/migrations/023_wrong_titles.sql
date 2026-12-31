-- "This is the wrong movie" (6.C32, K.C52; store, wrong.go).
--
-- wrong_words: who says it of which title, of which match and which answer to
-- it (match_of, an episode's series, revision and answered_at, as katalog-api
-- gave them), and once one of them is another, since when (ended_at): 30 days
-- later the row goes.
--
-- wrong_titles: how the catalog is told how many people say it of a title, and
-- of which match. seq rises with each change, sent is the last one the catalog
-- has, next_at when the next try is due, told_at when it last took the number.
-- It names no account.
--
-- wrong_presses: when an account last said it or took it back, for the limit
-- of 20 in 10 minutes. It names no title, and older times are taken out.
--
-- Whatever deletes a word tells the catalog the lower number: the trigger on
-- wrong_words counts seq up. The one on deleted_accounts takes the words of an
-- account that an earlier chino-api deletes beside this one.
BEGIN;

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS wrong_words (
  user_id     TEXT        NOT NULL,
  item_id     TEXT        NOT NULL,
  match_of    TEXT        NOT NULL,
  revision    INTEGER     NOT NULL,
  answered_at TIMESTAMPTZ,
  said_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  ended_at    TIMESTAMPTZ,
  PRIMARY KEY (user_id, item_id)
);

CREATE INDEX IF NOT EXISTS idx_wrong_words_item ON wrong_words (item_id);
CREATE INDEX IF NOT EXISTS idx_wrong_words_ended ON wrong_words (ended_at) WHERE ended_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS wrong_titles (
  item_id     TEXT        PRIMARY KEY,
  seq         BIGINT      NOT NULL DEFAULT 1,
  sent        BIGINT      NOT NULL DEFAULT 0,
  match_of    TEXT        NOT NULL,
  revision    INTEGER     NOT NULL,
  answered_at TIMESTAMPTZ,
  next_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  told_at     TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_wrong_titles_unsent ON wrong_titles (next_at) WHERE seq > sent;

CREATE TABLE IF NOT EXISTS wrong_presses (
  user_id TEXT          PRIMARY KEY,
  at      TIMESTAMPTZ[] NOT NULL
);

CREATE OR REPLACE FUNCTION wrong_words_deleted() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
  UPDATE wrong_titles SET seq = seq + 1, next_at = now()
  WHERE item_id IN (SELECT item_id FROM gone);
  RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS wrong_words_deleted ON wrong_words;
CREATE TRIGGER wrong_words_deleted AFTER DELETE ON wrong_words
  REFERENCING OLD TABLE AS gone FOR EACH STATEMENT EXECUTE FUNCTION wrong_words_deleted();

-- The titles before the words, in their order, as everywhere: two who lock both
-- never wait for each other.
CREATE OR REPLACE FUNCTION wrong_words_of_deleted_account() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
  PERFORM 1 FROM wrong_titles WHERE item_id IN (SELECT item_id FROM wrong_words WHERE user_id = NEW.user_id)
    ORDER BY item_id FOR UPDATE;
  DELETE FROM wrong_words WHERE user_id = NEW.user_id;
  DELETE FROM wrong_presses WHERE user_id = NEW.user_id;
  RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS wrong_words_of_deleted_account ON deleted_accounts;
CREATE CONSTRAINT TRIGGER wrong_words_of_deleted_account AFTER INSERT OR UPDATE ON deleted_accounts
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION wrong_words_of_deleted_account();

COMMIT;
