CREATE TABLE user (
  id                   INTEGER PRIMARY KEY,
  username             TEXT    NOT NULL UNIQUE,
  display_name         TEXT    NOT NULL,
  password_hash        TEXT    NOT NULL,  -- Argon2id, PHC string format
  created_at           INTEGER NOT NULL,
  password_changed_at  INTEGER NOT NULL,
  disabled_at          INTEGER
) STRICT;

CREATE TABLE camera (
  id          INTEGER PRIMARY KEY,
  key         TEXT    NOT NULL UNIQUE,  -- Frigate's camera name
  name        TEXT    NOT NULL,
  room        TEXT    NOT NULL,
  status      TEXT    NOT NULL CHECK (status IN ('planned', 'active', 'retired')),
  stream      TEXT    NOT NULL,         -- go2rtc stream name
  sort        INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  retired_at  INTEGER
) STRICT;

CREATE TABLE zone (
  id            INTEGER PRIMARY KEY,
  camera_id     INTEGER NOT NULL REFERENCES camera (id),
  frigate_name  TEXT    NOT NULL UNIQUE,
  type          TEXT    NOT NULL CHECK (type IN ('door', 'bowls', 'couch', 'bed'))
) STRICT;

-- Zones and cameras share one MQTT topic level, so their names must differ.
CREATE TRIGGER zone_name_insert BEFORE INSERT ON zone
WHEN EXISTS (SELECT 1 FROM camera WHERE key = NEW.frigate_name)
BEGIN SELECT RAISE(ABORT, 'zone name matches a camera name'); END;

CREATE TRIGGER zone_name_update BEFORE UPDATE OF frigate_name ON zone
WHEN EXISTS (SELECT 1 FROM camera WHERE key = NEW.frigate_name)
BEGIN SELECT RAISE(ABORT, 'zone name matches a camera name'); END;

CREATE TRIGGER camera_key_insert BEFORE INSERT ON camera
WHEN EXISTS (SELECT 1 FROM zone WHERE frigate_name = NEW.key)
BEGIN SELECT RAISE(ABORT, 'camera name matches a zone name'); END;

CREATE TRIGGER camera_key_update BEFORE UPDATE OF key ON camera
WHEN EXISTS (SELECT 1 FROM zone WHERE frigate_name = NEW.key)
BEGIN SELECT RAISE(ABORT, 'camera name matches a zone name'); END;

CREATE TABLE monitoring_session (
  id                INTEGER PRIMARY KEY,
  requested_at      INTEGER NOT NULL,
  started_by        INTEGER REFERENCES user (id),  -- NULL: the hub itself, e.g. after a restart
  started_at        INTEGER,                       -- when Frigate confirmed; NULL if it never did
  end_requested_by  INTEGER REFERENCES user (id),
  end_requested_at  INTEGER,
  ended_at          INTEGER,
  end_reason        TEXT CHECK (end_reason IN ('user', 'restart', 'hub_down', 'failure')),
  settled_at        INTEGER                        -- first sustained rest; time to settle
) STRICT;

CREATE INDEX monitoring_session_requested ON monitoring_session (requested_at);

CREATE TABLE session_camera (
  session_id    INTEGER NOT NULL REFERENCES monitoring_session (id),
  camera_id     INTEGER NOT NULL REFERENCES camera (id),
  confirmed_at  INTEGER,
  PRIMARY KEY (session_id, camera_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE camera_outage (
  id          INTEGER PRIMARY KEY,
  camera_id   INTEGER NOT NULL REFERENCES camera (id),
  session_id  INTEGER REFERENCES monitoring_session (id),
  started_at  INTEGER NOT NULL,
  ended_at    INTEGER,
  cause       TEXT    NOT NULL CHECK (cause IN ('offline', 'frigate_down', 'mqtt_down', 'hub_down'))
) STRICT;

CREATE INDEX camera_outage_started ON camera_outage (started_at);

CREATE TABLE event (
  id            INTEGER PRIMARY KEY,
  camera_id     INTEGER NOT NULL REFERENCES camera (id),
  session_id    INTEGER REFERENCES monitoring_session (id),
  frigate_id    TEXT    NOT NULL UNIQUE,
  source        TEXT    NOT NULL CHECK (source IN ('object', 'audio')),
  label         TEXT    NOT NULL,
  started_at    INTEGER NOT NULL,
  ended_at      INTEGER,
  top_score     REAL,
  zones         TEXT    NOT NULL DEFAULT '[]' CHECK (json_valid(zones)),  -- zone ids entered
  has_snapshot  INTEGER NOT NULL DEFAULT 0 CHECK (has_snapshot IN (0, 1)),
  has_clip      INTEGER NOT NULL DEFAULT 0 CHECK (has_clip IN (0, 1))
) STRICT;

CREATE INDEX event_started ON event (started_at);
CREATE INDEX event_camera_started ON event (camera_id, started_at);

CREATE TABLE sound_episode (
  id              INTEGER PRIMARY KEY,
  camera_id       INTEGER NOT NULL REFERENCES camera (id),
  session_id      INTEGER REFERENCES monitoring_session (id),
  kind            TEXT    NOT NULL CHECK (kind IN ('bark', 'whine', 'howl')),
  started_at      INTEGER NOT NULL,
  ended_at        INTEGER,
  detections      INTEGER NOT NULL DEFAULT 0,  -- one-second detections
  peak_dbfs       REAL,
  mean_dbfs       REAL,
  first_event_id  INTEGER REFERENCES event (id) ON DELETE SET NULL
) STRICT;

CREATE INDEX sound_episode_started ON sound_episode (started_at);

-- The activity track holds one state at a time, fused across cameras; its
-- camera is where he is. Signals can overlap it.
CREATE TABLE state_period (
  id          INTEGER PRIMARY KEY,
  session_id  INTEGER REFERENCES monitoring_session (id),
  track       TEXT    NOT NULL,
  state       TEXT    NOT NULL,
  camera_id   INTEGER REFERENCES camera (id),
  zone_id     INTEGER REFERENCES zone (id),
  started_at  INTEGER NOT NULL,
  ended_at    INTEGER,  -- NULL while open
  CHECK (
    (track = 'activity' AND state IN ('no_data', 'not_visible', 'resting', 'active', 'playing'))
    OR (track = 'signal' AND state IN ('pacing', 'at_door'))
  )
) STRICT;

CREATE INDEX state_period_started ON state_period (started_at);

CREATE TABLE login_session (
  id            INTEGER PRIMARY KEY,
  user_id       INTEGER NOT NULL REFERENCES user (id),
  token_hash    BLOB    NOT NULL UNIQUE CHECK (length(token_hash) = 32),  -- SHA-256 of the cookie token
  device        TEXT    NOT NULL,
  created_at    INTEGER NOT NULL,
  last_seen_at  INTEGER NOT NULL,
  expires_at    INTEGER NOT NULL,
  revoked_at    INTEGER
) STRICT;

CREATE TABLE push_subscription (
  id                INTEGER PRIMARY KEY,
  user_id           INTEGER NOT NULL REFERENCES user (id),
  login_session_id  INTEGER REFERENCES login_session (id) ON DELETE SET NULL,
  endpoint          TEXT    NOT NULL UNIQUE,
  p256dh            TEXT    NOT NULL,
  auth              TEXT    NOT NULL,
  created_at        INTEGER NOT NULL,
  last_ok_at        INTEGER,
  last_error_at     INTEGER,
  failures          INTEGER NOT NULL DEFAULT 0,
  disabled_at       INTEGER
) STRICT;

CREATE TABLE alert (
  id                INTEGER PRIMARY KEY,
  kind              TEXT    NOT NULL CHECK (kind IN ('bark', 'whine', 'howl', 'door', 'pacing', 'settle', 'monitoring', 'health', 'restart', 'summary')),
  camera_id         INTEGER REFERENCES camera (id),
  event_id          INTEGER REFERENCES event (id) ON DELETE SET NULL,
  sound_episode_id  INTEGER REFERENCES sound_episode (id) ON DELETE SET NULL,
  rule              TEXT    NOT NULL,
  triggered_at      INTEGER NOT NULL,  -- Frigate's time for the trigger
  decided_at        INTEGER NOT NULL,
  label             TEXT    NOT NULL   -- the push text
) STRICT;

CREATE INDEX alert_decided ON alert (decided_at);

CREATE TABLE alert_delivery (
  id               INTEGER PRIMARY KEY,
  alert_id         INTEGER NOT NULL REFERENCES alert (id) ON DELETE CASCADE,
  user_id          INTEGER NOT NULL REFERENCES user (id),
  subscription_id  INTEGER REFERENCES push_subscription (id) ON DELETE SET NULL,
  status           TEXT    NOT NULL CHECK (status IN ('queued', 'sent', 'failed', 'muted', 'cooldown', 'gone')),
  sent_at          INTEGER,
  http_status      INTEGER,
  opened_at        INTEGER
) STRICT;

CREATE INDEX alert_delivery_alert ON alert_delivery (alert_id);

-- One row a minute per camera, plus a host row with no camera.
CREATE TABLE health_sample (
  at            INTEGER NOT NULL,
  camera_id     INTEGER REFERENCES camera (id),
  cpu_pct       REAL,
  temp_c        REAL,
  mem_avail_mb  INTEGER,
  disk_free_mb  INTEGER,
  db_mb         INTEGER,
  raw_mb        INTEGER,
  camera_fps    REAL,
  detect_fps    REAL,
  skipped_fps   REAL,
  status        TEXT CHECK (status IN ('online', 'offline', 'disabled'))
) STRICT;

CREATE INDEX health_sample_at ON health_sample (at);

-- The operational log. Anything container logs must not hold goes here.
CREATE TABLE system_event (
  id         INTEGER PRIMARY KEY,
  at         INTEGER NOT NULL,
  camera_id  INTEGER REFERENCES camera (id),
  user_id    INTEGER REFERENCES user (id),
  kind       TEXT    NOT NULL,
  detail     TEXT    NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX system_event_at ON system_event (at);

-- Rows exist only for values changed from the defaults in code.
CREATE TABLE setting (
  key         TEXT    PRIMARY KEY,
  value       TEXT    NOT NULL CHECK (json_valid(value)),
  updated_at  INTEGER NOT NULL,
  updated_by  INTEGER REFERENCES user (id)
) STRICT, WITHOUT ROWID;

CREATE TABLE camera_setting (
  camera_id   INTEGER NOT NULL REFERENCES camera (id),
  key         TEXT    NOT NULL,
  value       TEXT    NOT NULL CHECK (json_valid(value)),
  updated_at  INTEGER NOT NULL,
  updated_by  INTEGER REFERENCES user (id),
  PRIMARY KEY (camera_id, key)
) STRICT, WITHOUT ROWID;

CREATE TABLE user_setting (
  user_id     INTEGER NOT NULL REFERENCES user (id),
  key         TEXT    NOT NULL,
  value       TEXT    NOT NULL CHECK (json_valid(value)),
  updated_at  INTEGER NOT NULL,
  PRIMARY KEY (user_id, key)
) STRICT, WITHOUT ROWID;

-- Hourly totals, kept after the detail is deleted. No camera: the fused view.
CREATE TABLE rollup_hour (
  hour       INTEGER NOT NULL,  -- start of the hour
  camera_id  INTEGER REFERENCES camera (id),
  metric     TEXT    NOT NULL,
  value      REAL    NOT NULL
) STRICT;

CREATE UNIQUE INDEX rollup_hour_key ON rollup_hour (hour, ifnull(camera_id, 0), metric);

CREATE TABLE meta (
  key    TEXT PRIMARY KEY,
  value  TEXT NOT NULL
) STRICT, WITHOUT ROWID;
