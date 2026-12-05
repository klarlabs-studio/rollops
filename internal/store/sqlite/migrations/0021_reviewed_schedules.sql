ALTER TABLE plans ADD COLUMN scheduled_for TEXT NOT NULL DEFAULT '';

CREATE TABLE deployment_schedules (
    plan_id       TEXT PRIMARY KEY REFERENCES plans(id) ON DELETE CASCADE,
    target_ref    TEXT NOT NULL,
    actor_id      TEXT NOT NULL,
    actor_kind    TEXT NOT NULL,
    queued_at     TEXT NOT NULL,
    due_unix_us   INTEGER NOT NULL,
    finished_at   TEXT NOT NULL DEFAULT '',
    cancelled     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX deployment_schedules_due ON deployment_schedules(due_unix_us) WHERE finished_at = '';
