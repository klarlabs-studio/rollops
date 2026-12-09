# Applying stored plans through the existing engine

R4 connects `DeploymentService` to the rollout engine used by the local CLI
and daemon. The service observes the target when creating a plan. At apply,
it checks the stored plan hash, expiry, environment revision, and policy
decision. The engine rechecks the observed fingerprint under its target
lease before saving the rollout or changing the target.

```sh
rollops rollout apply --plan-id "$PLAN_ID"
```

With `ROLLOPS_DAEMON` set, the CLI sends the ID to the daemon's existing
gRPC `Apply` method. The daemon checks the authenticated caller's
`rollouts.apply` permission against the environment and target from the stored
plan. In-process mode uses the invoking OS user and the local database. Use
`rollops rollout status "$PLAN_ID"` to inspect the rollout. Apply returns `verifying`
when the target operation finishes successfully. Verification and promotion
use the existing lifecycle. Repeating an applicable plan returns its current
rollout state using the same ID.

The first adapter handles a rolling deployment of a single OCI image to one
existing Kubernetes binding. The binding supplies `ref`, `namespace`,
`resource`, and an inline single-container Deployment `manifest`, with optional
`criticality`. The manifest is applied as written apart from the container
image; [the catalog API reference](../api-v1.md) lists the rules it must meet. Use the same `ref` as the existing rollout for that target so
both paths share a lease and history. The release's immutable `app` artifact supplies the image digest. The service persists the digest and hashed fingerprints with the plan.

Plan creation is currently an application service operation. The release and
environment commands are scheduled for R13. Stored plans with unmet approvals
stop before admission until R10 adds approvals bound to a plan. Legacy
`rollops rollout apply <config.yaml>` continues to use the existing approval lifecycle.
