-- 0031_retirement_intents stores the durable target fence before removal.
-- The approved inventory stays in the immutable retirement plan.
CREATE TABLE retirement_intents (
    plan_id          TEXT PRIMARY KEY REFERENCES plans(id),
    plan_hash        TEXT NOT NULL,
    previous_plan_id TEXT NOT NULL REFERENCES plans(id),
    target_ref       TEXT NOT NULL UNIQUE,
    admitted_at      TEXT NOT NULL,
    completed_at    TEXT NOT NULL DEFAULT ''
);
