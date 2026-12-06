ALTER TABLE channel_prefs ADD notify text;

CREATE TABLE IF NOT EXISTS notify_all (
    channel_id uuid,
    user_id uuid,
    PRIMARY KEY (channel_id, user_id)
);
