-- Durable plan-bound approvals. Previous plans and rollout rows are unchanged.
CREATE TABLE plan_approvals (
    id           TEXT PRIMARY KEY,
    plan_id      TEXT NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
    plan_hash    TEXT NOT NULL,
    principal_id TEXT NOT NULL,
    principal    TEXT NOT NULL,
    decision     TEXT NOT NULL CHECK (decision IN ('granted', 'denied')),
    reason       TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    expires_at   TEXT NOT NULL,
    UNIQUE (plan_id, plan_hash, principal_id)
);
