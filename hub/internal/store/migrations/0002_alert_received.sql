-- When the phone reported that the push arrived, on the hub's clock.
ALTER TABLE alert_delivery ADD COLUMN received_at INTEGER;

CREATE INDEX alert_episode ON alert (sound_episode_id);
