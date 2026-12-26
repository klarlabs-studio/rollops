-- The result of each watch's latest drift check per target (#353): whether
-- it found drift, whether it compared the payload, the provider-safe digests
-- it compared, and when the check started. The drift report, the dashboard,
-- the API and the alerts read this, so they say what the catalog's drift
-- events say. Additive: target_state, which plans write, is unchanged.
CREATE TABLE IF NOT EXISTS watch_observations (
    target_ref        TEXT PRIMARY KEY,
    drifted           INTEGER NOT NULL,
    payload_compared  INTEGER NOT NULL,
    expected          TEXT NOT NULL,
    observed          TEXT NOT NULL,
    started_at        TEXT NOT NULL,
    started_unix_nano INTEGER NOT NULL
);
