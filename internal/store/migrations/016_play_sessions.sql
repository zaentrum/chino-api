-- play_sessions (P.C7): one player on one device, from its opening until it
-- is closed or stopped, or until 90 seconds pass without a beat, 6 hours at
-- most; a download, which sends no beat, until the phone closes it. A row
-- keeps who plays (the account's id and name as the bearer gave them), the
-- kind, the device, the app, the highest quality it started with, when it
-- began, its last beat (when, the title, the state, the position and the
-- height), and when, by whom and how it ended. No pass is kept: the
-- session's pass names the row's id, signed.
--
-- A row whose time ran out has no ended_at until something looks at it
-- (store, plays.go), which then writes when it ended, once and for good. An
-- ended row is deleted a day after its end (store.SweepPlaySessions, at the
-- start and hourly), and every row of an account with the account. The times
-- are the database's, with their time zone.
BEGIN;

CREATE TABLE IF NOT EXISTS play_sessions (
  id            VARCHAR(32) PRIMARY KEY,
  user_id       TEXT        NOT NULL,
  user_name     TEXT        NOT NULL,
  kind          VARCHAR(8)  NOT NULL CHECK (kind IN ('play', 'zap', 'download')),
  item_id       VARCHAR(36) NOT NULL,
  extra_id      VARCHAR(36),
  device_id     VARCHAR(64) NOT NULL,
  device_name   TEXT        NOT NULL,
  device_kind   VARCHAR(8)  NOT NULL CHECK (device_kind IN ('tv', 'phone', 'tablet', 'computer')),
  client        TEXT        NOT NULL,
  max_height    INTEGER,
  started_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at    TIMESTAMPTZ NOT NULL,
  last_beat_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  state         VARCHAR(8)  CHECK (state IN ('playing', 'paused')),
  position_sec  INTEGER,
  height        INTEGER,
  ended_at      TIMESTAMPTZ,
  ended_by      VARCHAR(8)  CHECK (ended_by IN ('admin', 'self', 'timeout')),
  ended_by_name TEXT,
  CHECK ((ended_at IS NULL) = (ended_by IS NULL))
);

-- One a device: of an account's sessions that have not ended, one player and
-- one download on each device. It finds an account's open sessions too.
CREATE UNIQUE INDEX IF NOT EXISTS idx_play_sessions_one_a_device
  ON play_sessions (user_id, device_id, (kind = 'download'))
  WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_play_sessions_user
  ON play_sessions (user_id);

CREATE INDEX IF NOT EXISTS idx_play_sessions_ended
  ON play_sessions (ended_at);

COMMIT;
