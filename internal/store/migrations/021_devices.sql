-- devices (14.C11): the devices of an account that are there, one row for
-- each while its app holds its connection (store, devices.go). A row keeps
-- the account, the app's installation id, what the device calls itself, its
-- kind and app, whether the account's other devices are told of it (shown),
-- what it can be asked for (can), and which connection of which instance of
-- chino-api it is there by. That instance refreshes it every 20 seconds; a
-- row whose connection closed 10 seconds ago, or that nobody refreshed for
-- 45, is of a device that is gone, and is deleted. Nothing is kept of a
-- device over time, and every row goes with its account.
--
-- play_sessions gains what a beat says since 14.C11: the state loading; when
-- the position was said, by the database's clock; and said, the rest of it
-- (durationSec, rate, audio, subtitle, volume, muted, part), a field for each
-- a beat has said. device_shown is what the session's device last said of
-- being shown, for a session that goes on after its device has gone; NULL
-- for a device that was never there, as an older app's.
BEGIN;

CREATE TABLE IF NOT EXISTS devices (
  user_id      TEXT        NOT NULL,
  device_id    VARCHAR(32) NOT NULL,
  name         TEXT        NOT NULL,
  kind         VARCHAR(8)  NOT NULL CHECK (kind IN ('tv', 'phone', 'tablet', 'computer')),
  client       TEXT        NOT NULL,
  shown        BOOLEAN     NOT NULL,
  can          TEXT[]      NOT NULL,
  instance     VARCHAR(32) NOT NULL,
  conn         VARCHAR(32) NOT NULL,
  since        TIMESTAMPTZ NOT NULL DEFAULT now(),
  refreshed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  closed_at    TIMESTAMPTZ,
  PRIMARY KEY (user_id, device_id)
);

ALTER TABLE play_sessions
  ADD COLUMN IF NOT EXISTS position_at  TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS said         JSONB NOT NULL DEFAULT '{}',
  ADD COLUMN IF NOT EXISTS device_shown BOOLEAN;

ALTER TABLE play_sessions DROP CONSTRAINT IF EXISTS play_sessions_state_check;
ALTER TABLE play_sessions ADD CONSTRAINT play_sessions_state_check
  CHECK (state IN ('playing', 'paused', 'loading'));

COMMIT;
