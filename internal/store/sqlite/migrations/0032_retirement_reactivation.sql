-- Keep completed retirement receipts and record the deployment that lifted each fence.
CREATE TABLE retirement_reactivations (
    id                  INTEGER PRIMARY KEY,
    retirement_plan_id  TEXT NOT NULL UNIQUE REFERENCES retirement_intents(plan_id),
    deployment_plan_id  TEXT NOT NULL UNIQUE REFERENCES plans(id)
);

DROP INDEX one_initial_retirement_per_target;
CREATE UNIQUE INDEX one_initial_retirement_per_deployment ON retirement_intents(target_ref, previous_plan_id) WHERE supersedes IS NULL;
