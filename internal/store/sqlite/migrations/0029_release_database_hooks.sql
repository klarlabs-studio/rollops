ALTER TABLE releases ADD COLUMN database_hooks TEXT NOT NULL DEFAULT '{}';
CREATE TABLE reviewed_database_progress (
    rollout_id TEXT PRIMARY KEY REFERENCES rollouts(id),
    checkpoint TEXT NOT NULL
);
