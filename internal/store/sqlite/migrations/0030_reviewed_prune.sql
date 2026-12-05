CREATE TABLE reviewed_prune_progress (
    rollout_id TEXT PRIMARY KEY REFERENCES rollouts(id),
    checkpoint TEXT NOT NULL
);
