-- 0014_deployment_plans stores immutable, hash-verified deployment plans.
-- Back up before upgrading. An older binary can read the original schema.
-- To remove this migration offline, restore the pre-upgrade backup. Dropping
-- the table and migration record would discard all saved plans.

-- Operations, the policy decision and the rollback are stored as JSON on the
-- row because a plan is only ever read whole: nothing queries one operation.
--
-- The value of a change marked sensitive is never written here (INV-012). The
-- plan's own hash excludes those values for exactly this reason, so a redacted
-- plan read back out still verifies against the hash it was approved under.
CREATE TABLE plans (
    id             TEXT PRIMARY KEY,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    release_id     TEXT NOT NULL REFERENCES releases(id),
    base_revision  INTEGER NOT NULL,
    strategy       TEXT NOT NULL,
    operations     TEXT NOT NULL DEFAULT '[]',   -- JSON array of PlannedOperation
    policy         TEXT NOT NULL,                -- JSON Decision, risk inside it
    rollback_plan  TEXT NOT NULL DEFAULT 'null', -- JSON RollbackPlan or null
    created_by     TEXT NOT NULL,                -- JSON Principal, redacted
    created_at     TEXT NOT NULL,                -- RFC3339Nano
    expires_at     TEXT NOT NULL,
    hash           TEXT NOT NULL                 -- "algorithm:hex"
);
