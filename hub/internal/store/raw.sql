CREATE TABLE message (
  id           INTEGER PRIMARY KEY,
  received_at  INTEGER NOT NULL,
  camera       TEXT,                 -- Frigate's camera name; NULL if the topic isn't about one camera
  topic        TEXT    NOT NULL,
  retained     INTEGER NOT NULL CHECK (retained IN (0, 1)),
  compressed   INTEGER NOT NULL CHECK (compressed IN (0, 1)),  -- raw DEFLATE
  payload      BLOB    NOT NULL
) STRICT;

-- Frigate's per-second loudness topic, kept compact.
CREATE TABLE audio_level (
  at      INTEGER NOT NULL,
  camera  TEXT    NOT NULL,
  dbfs    INTEGER NOT NULL  -- tenths of a dB
) STRICT;

PRAGMA user_version = 1;
