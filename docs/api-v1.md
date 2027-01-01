# Rollops v1 catalog API

The daemon serves catalog resources under `/v1` over HTTP/JSON and as
`rollops.v1.RollOps` over gRPC. Both use daemon authentication and the same
RBAC and deployment policy. The [protobuf schema](../proto/rollops/v1/catalog.proto) defines catalog requests,
responses, and enums. HTTP uses protobuf JSON with snake_case field names.

Catalog creation requires `catalog.manage`, which the default administrator
role grants. Add this permission to the equivalent role when using a custom
policy. Catalog reads require unscoped `rollouts.status`. Deployment permissions
can be scoped to the target or environment. The server identifies the caller
from the bearer token. Requests do not include an actor.

GitOps watches do not need `catalog.manage`. A watch registers the release its
Git declaration carries, using `catalog.declare` scoped to its target, and only
after signature and provenance verification admits it. Keep the administrator
token for break-glass use. See
[ADR-0010](adr/0010-git-declares-the-release-and-verification-admits-it.md) and
[image automation](image-automation.md).

For the upgrade sequence, see [Upgrade to RollOps v1](upgrade-v1.md).

## Deploy a release

1. Create a project and environment under `/v1/projects`. Register the artifact
   with its digest, then create the release with its source revision and artifact
   references. This walkthrough uses a rolling deployment. The artifact and
   strategy must match the environment target capabilities.
2. Send `POST /v1/environments/{id}/deployments:plan` with `release_id` and
   `strategy: STRATEGY_ROLLING`. Planning reads the target and records the
   proposal and policy decision.
3. When policy requires approval, a permitted reviewer sends
   `POST /v1/deployment-plans/{id}:review` with the exact `plan_hash` and a
   `granted` boolean. Denials also require a `reason`.
4. Send `POST /v1/deployment-plans/{id}:apply` with `plan_hash`. HTTP returns
   202 once the deployment is recorded. An admitted deployment continues
   after the request disconnects. The daemon marks interrupted applies as
   failed after the target lease clears. Inspect the target after a failure
   before planning again.
5. Poll `GET /v1/deployments/{id}` and inspect
   `GET /v1/deployments/{id}/events`. Apply completion moves the deployment to
   verification. Use `:verify` to run the checks and obtain a verification
   run ID. Use `:promote` to run the promotion gates and finish the deployment.
6. When the live state matches a previously promoted v1 release in the same
   environment, a new plan for a distinct release includes a rollback
   operation with the reviewed release and snapshot checksum. Apply rejects
   the plan if that baseline changes. Use `:rollback` to restore the reviewed
   snapshot after deployment or once an active or paused canary has recorded
   a step. Rollback stops the canary and restores the reviewed release and any
   configured delivery controls. If the admitted plan has no rollback operation,
   plan and deploy the previous release as a new deployment. A restore remains
   in `ROLLING_BACK` until the target fingerprint and health pass verification.
   Rollops also checks live
   drift when the target supports it. If verification fails, retry
   `:rollback` after inspecting the target. An already-applied snapshot
   can be verified without another write.
   After a failed deployment, the live fingerprint must match the failed
   release or the reviewed baseline. A different fingerprint returns a conflict.
   The reviewed snapshot must target the same destination. An inline OCI
   deployment cannot roll back to a snapshot for a different Kubernetes
   namespace or resource.
   Use `:cancel` with a `reason` to stop further work on an eligible deployment.
   The timeline records the caller and reason. Cancellation leaves changes that
   already reached the target in place.
   Use `:pause` to hold a canary at its current step and `:resume` to restart
   that step's bake. After inconclusive health holds a rolling deployment,
   use `:resume` to recheck the deployed release without reapplying it.
   Both actions record the caller and accept a reason.

## Reviewed workload retirement

A promoted manifest or Helm deployment on a registered Kubernetes namespace
can be retired through a reviewed plan. Removing its GitOps declaration leaves
the workload running.

| Step | HTTP | gRPC | Permission |
| --- | --- | --- | --- |
| Review the live inventory | `POST /v1/deployments/{id}:plan-retirement` | `CreateRetirementPlan` | `rollouts.retire` |
| Approve the exact plan hash | `POST /v1/deployment-plans/{id}:review` | `ReviewPlan` | `rollouts.approve` |
| Execute or resume | `POST /v1/deployment-plans/{id}:retire` | `ExecuteRetirement` | `rollouts.retire` |
| Read the durable receipt | `GET /v1/deployment-plans/{id}/retirement` | `GetRetirement` | `rollouts.status` |

The retirement plan lists exact resource identities and revisions. A different
human must approve it. Execute sends the reviewed `plan_hash` and returns a
receipt once the target confirms removal. Kubernetes finalizers can delay
completion. The receipt is available as soon as intent is admitted and carries
a completion time when removal is verified. Resend the same plan ID and hash
to resume after interruption. The binding stays fenced against deployment,
until a separately reviewed deployment explicitly reactivates it.

If the reviewed live inventory changes, request a new plan with
`supersedes_plan_id` set to the current pending retirement. The new plan needs
its own approval. Persistent volume claims are retained.

The CLI uses `rollops retire plan <deployment-id>`, `rollops review`,
`rollops retire apply <plan-id> --plan-hash <hash>`, and
`rollops retire status <plan-id>`. Use `--supersedes <plan-id>` when
planning a replacement. MCP provides `rollops.plan_retirement`,
`rollops.review_plan`, `rollops.execute_retirement`, and
`rollops.get_retirement` for the same workflow. In the dashboard, open the promoted
deployment and choose **Plan retirement**. Share the saved plan ID with the
reviewer. Reopen that plan to execute it or read its receipt.

To reactivate the binding, create an immediate deployment plan for the
environment and release with
`rollops plan <environment-id> --release <release-id> --strategy rolling --reactivates-retirement <completed-plan-id>`.
A different human approves the new hash with `rollops review`. Submit the
approved plan with `rollops deploy --plan-id <id> --plan-hash <hash>`.
The API and MCP accept `reactivates_retirement_plan_id` on the existing
deployment planning call. Planning requires `rollouts.plan` and
`rollouts.retire` for the target. Admission requires `rollouts.apply` and
`rollouts.retire`. In the dashboard, reopen the completed retirement and
choose **Plan reactivation**. Once reviewed, use **Deploy and reactivate** on
the new plan. Deployments planned before retirement remain stale.

### Relinquish a target without deleting it

Relinquishing ends RollOps' management of a target and leaves what runs there
as it is (ADR-0009 amendment, #417). Use it when another owner takes the
object over, or to keep an object that retirement cannot cover. RollOps then
stops deploying to the target and reporting it as drifted or unobserved. Its
history and timeline stay readable.

| Step | HTTP | gRPC | Permission |
| --- | --- | --- | --- |
| Review | `POST /v1/deployments/{id}:plan-relinquishment` | `CreateRelinquishmentPlan` | `rollouts.retire` |
| Execute | `POST /v1/deployment-plans/{id}:relinquish` | `ExecuteRelinquishment` | `rollouts.retire` |
| Read the receipt | `GET /v1/deployment-plans/{id}/retirement` | `GetRetirement` | `rollouts.status` |

- **One operation, `relinquish`.** The plan has one operation of that kind,
  and the hash the approver confirms covers it. Like a retirement, it needs
  a different person's approval. An agent may plan a relinquishment, but
  cannot approve one.
- **Nothing on the target changes.** Planning asks the target nothing, and
  executing writes nothing to it. Execution waits for a settled target: it
  is refused while a deployment, pause or rollback is in flight, or while a
  reviewed database hook may still run there.
- **Done at once.** Execution records the fence as completed in one
  transaction, so a relinquishment is never pending. A second call returns
  the same receipt. The receipt's `ending` is `relinquish`; a retirement's is
  `retire`.
- **Never over a started retirement.** A relinquishment is refused while
  any retirement fence exists on the target. A retirement that has started
  may already have deleted part of the workload; finish or renew it instead.
- **Separate from retirement for policy.** Governance receives the action
  `relinquish`, apart from `retire`. A policy that forbids `retire` does not
  forbid `relinquish`; to forbid both, deny both. `ExecuteRetirement`
  refuses a relinquishment plan, and `ExecuteRelinquishment` refuses a
  retirement plan.
- **The refusal says which fence holds.** A deployment to a fenced target is
  refused with `CONFLICT`. Its message names the fencing plan and says
  whether the target was retired, relinquished, or has a retirement pending.

The CLI uses `rollops relinquish plan <deployment-id>`, `rollops review`,
`rollops relinquish apply <plan-id> --plan-hash <hash>`, and
`rollops relinquish status <plan-id>`. A completed relinquishment prints as
`relinquished`. MCP provides `rollops.plan_relinquishment` and
`rollops.execute_relinquishment`. In the dashboard, open the promoted
deployment and choose **Plan relinquishment**.

To take a relinquished target back, use the reviewed reactivation above with
the relinquishment's plan ID. The new owner may have changed the object: the
reactivation plan's `manifest.checksum` change starts from the live object's
fingerprint, so the approver sees what RollOps would take over and
overwrite.

An older rollopsd answers the relinquishment RPCs with `Unimplemented`, so it
can never retire in their place. One that reads a store written by this
version sees a relinquished target as a completed retirement: it refuses
deployments there and leaves it out of drift. It also refuses to execute a
relinquishment plan, and its dashboard labels the target "retired".

## Read fleet status

Use `rollops fleet <group>` to see the latest visible rollout per observed target
and the totals for its phases. Use `GET /v1/target-groups?filter=<group>`,
`rollops.v1.RollOps/GetFleetStatus` over gRPC, or `rollops.get_fleet_status`
over MCP for the same report. The member list is paginated. An entry carries
either a v1 deployment ID or the retained rollout ID. Totals respect the
caller's status permissions.

## Read recent target activity

Use `rollops recent-target-activity --output json`, `GET /v1/recent-target-activity`,
`rollops.v1.RollOps/ListRecentTargetActivity`, or `rollops.list_recent_target_activity`
over MCP. This query requires unscoped `rollouts.status` and pages saved records
from the most recent update onward. Each entry carries the target, phase, risk
score, initiator, and a v1 deployment ID or retained rollout ID. Use `target-history`
for individual transitions. The report excludes operator notes and makes no live
calls to targets.

## Read recorded fleet drift

Use `rollops target-drift --output json`, `GET /v1/target-drift`,
`rollops.v1.RollOps/ListTargetDrift`, or the MCP tool
`rollops.list_target_drift`. The report requires unscoped `rollouts.status`
and is paginated by target reference. It reports, for each target's latest
rollout, the result of the latest watch check: the same check that records
the catalog's drift events, so the report, the dashboard, the alerts and the
events agree. A check compares the live fingerprint with the declared release
and, unless the watch is marker-only, the live payload too. Only promoted or
rolled-back rollouts assert drift. Fingerprint digests allow comparison
without exposing raw provider observations. The query reads stored state and
makes no live target calls. Targets taken down by a completed workload
retirement are left out.

Each settled target carries an `observation`:

| `observation` | Meaning |
| --- | --- |
| `in_sync` | The latest check since the rollout settled found no drift, and it is recent. |
| `drifted` | The latest check since the rollout settled found drift. `drifted` is true only here. |
| `awaiting_observation` | Settled, and its first check is still due. |
| `unobserved` | No check since the rollout settled within the observation window, or the latest in-sync check is older than the window. No watch covers the target, or checking it fails. Nothing confirms its live state, and the dashboard lists it under Attention. |

A check that started before the rollout entered its current phase says
nothing about it and is not counted. `observed_at` is when the counted check
started. The observation window is 15 minutes, or three poll intervals when
`ROLLOPS_RECONCILE_INTERVAL` is longer than five minutes.

`observation` is empty while a rollout is in flight or was rejected; such a
rollout makes no claim about live state.

## Engage or lift an emergency freeze

Use `rollops freeze [reason...]` and `rollops unfreeze` to set the global
deployment switch. Both accept `--output json`. Over HTTP, send
`POST /v1/freeze` with an explicit `active` boolean and an optional `reason`.
Use `rollops.v1.RollOps/SetFreeze` over gRPC and `rollops.set_freeze` over MCP.
The console uses the same authorization. All callers, including the
in-process CLI when a policy file is configured, need unscoped
`rollouts.freeze`. Rollops persists the state and records the issuing principal.

## Schedule a reviewed deployment

Add `scheduledFor` (an RFC 3339 timestamp) to the create-plan request, or
pass `--scheduled-for` to `rollops plan`. The start time is visible in the
plan and covered by its hash. The plan expires 30 minutes after that start
time. Submit the exact plan ID and hash with the usual `:apply` request. It
returns one queued deployment without contacting the target. `rollops status`
and `rollops timeline` show its state and queue record.

The daemon tries to admit due deployments on its scheduling tick. Admission
uses the original caller's current `rollouts.apply` and `rollouts.schedule`
permissions for the target. Configure a binding for the caller or their
identity kind. Transient authentication groups are absent during scheduled
execution. The normal approval, emergency freeze, environment revision,
artifact integrity, and target fingerprint checks still apply. A stale plan
or one that expires before admission ends with a recorded failure. The
worker never creates a replacement plan. Running the same `rollops deploy`
command at or after the scheduled time can also admit the queued plan locally.
Use `rollops cancel` with a reason to withdraw a deployment before admission.
The console shows pending deployments and reviewed start times to callers
with `rollouts.status` for the target. Callers with `rollouts.apply` can
withdraw them from the console.

`rollops migrate config` carries a future `spec.schedule` into the v1 plan
request. A past timestamp needs a new reviewed start time. Applying the
original scheduled config directly returns the migration command.

Before starting the v1 daemon on a database with original schedules, inspect
the queue with `rollops migrate state` and resolve those schedules using the
previous version. Back up the database before the switch. The v1 daemon
reports pending original schedules at startup so they remain visible during
the upgrade. Use a newly reviewed v1 plan for future schedules.

## Retries and errors

Pass `Idempotency-Key` in HTTP or `idempotency_key` in the gRPC request. The
same caller can retry an operation over either transport. An identical request
reuses the recorded resource. A key with different inputs, or an unfinished
receipt whose outcome is uncertain, returns `CONFLICT`. Read the resource or
timeline to inspect an uncertain outcome. Artifact registration uses its
digest for replay.

HTTP errors include `code` and `message`. The equivalent gRPC status includes
the same code in `google.rpc.ErrorInfo.reason`. An expired plan, changed
target state, or hash mismatch returns `PLAN_STALE`. Create and review a new
plan in that case. An unmet review requirement returns `APPROVAL_REQUIRED`.

List endpoints accept `page_size` and an opaque `page_token`. Use the
response's `next_page_token` to continue. Environment reads return target
configuration and variable keys only. Keep command reasons free of credentials
and other secrets because reasons appear in the deployment timeline.

## MCP

Set `ROLLOPS_MCP_ADDR` to enable the daemon's MCP listener. MCP callers send
a bearer token configured in `ROLLOPS_MCP_TOKENS_FILE`, a JSON object mapping
tokens to agent names. `ROLLOPS_MCP_TOKENS` accepts the same JSON when no file
is configured. Each token authenticates as `agent:<name>`. The listener
requires TLS on external addresses and requires a client certificate when a
client CA is configured.

The typed tools share the HTTP and gRPC rollout service and policy. Default
agents can inspect and plan. Grant `catalog.manage` to agents allowed to
create releases. Grant `rollouts.apply`, `rollouts.promote`, or
`rollouts.rollback` to agents allowed to perform those actions, scoped to
the appropriate targets. Verify uses `rollouts.promote`. Cancel, pause, and
resume use `rollouts.apply`. Emergency freeze uses `rollouts.freeze`. A permitted
reviewer can record plan approvals through any v1 API.

| Workflow | Tools |
| --- | --- |
| Catalog | `rollops.list_projects`, `rollops.list_environments`, `rollops.inspect_environment`, `rollops.list_artifacts`, `rollops.list_releases`, `rollops.create_release` |
| Plan and apply | `rollops.plan_deployment`, `rollops.explain_plan`, `rollops.review_plan`, `rollops.apply_plan` |
| Inspect | `rollops.list_deployments`, `rollops.get_deployment`, `rollops.get_timeline`, `rollops.list_target_history` |
| Verify and advance | `rollops.verify_deployment`, `rollops.promote_deployment`, `rollops.rollback_deployment`, `rollops.cancel_deployment`, `rollops.pause_deployment`, `rollops.resume_deployment` |
| Emergency controls | `rollops.set_freeze` |

Tool results include a structured `data` object using the catalog field names.
Plan results include `approval_required`, which describes the stored policy
requirement. An authorized reviewer can call `rollops.review_plan` with the
exact `plan_id`, `plan_hash`, and an explicit `granted` boolean. Set `reason`
when denying. Review records the decision. Pass the same plan ID and hash to
`rollops.apply_plan`, then poll using the returned deployment ID. Tool failures expose `error.code` and
`error.message`. Approval and stale-plan failures also include
`next_actions`. List tools use the same pagination fields as HTTP and gRPC.
Pass `idempotency_key` to retry a mutation with the same authenticated
principal. Use `rollops.list_target_history` for both retained rollout
transitions and typed deployment transitions.

## Release CLI

The same commands run in-process with `ROLLOPS_DB` or against the daemon
with `ROLLOPS_DAEMON` and `ROLLOPS_TOKEN`. In-process commands use the OS
user as the principal. With `ROLLOPS_POLICY_FILE`, that user needs the
appropriate role bindings. Without a policy file, the local user has the
built-in admin role. Engine guardrails apply in both modes.

Create a project with `rollops project create checkout --output json`.
Use the returned `id` as `project_id` in the input files for these commands.

| Command | Catalog JSON request |
| --- | --- |
| `rollops environment create environment.json` | `CreateEnvironmentRequest` with `project_id`, `name`, `kind`, and deployment targets |
| `rollops artifact register artifact.json` | `RegisterArtifactRequest` with `project_id`, an immutable `digest` and `locator`, and `kind` |
| `rollops release create release.json` | `CreateReleaseRequest` with `project_id`, `version`, `source`, and artifact IDs |

Use the [protobuf schema](../proto/rollops/v1/catalog.proto) for the JSON field
names and enum values. For a rolling OCI image deployment to Kubernetes, use a single target with driver `kubernetes`. Set `ref`,
`namespace`, `resource`, and the inline single-container Deployment
`manifest` in its `config`. Each setting is an object containing a
`literal` string. Register a pinned OCI image and use its artifact ID with the
role `app` in the release. Save the environment and release IDs from the CLI
output.

The inline manifest is one `apps/v1` Deployment whose `metadata.namespace` and
name match `namespace` and `resource`. It has exactly one named container and
no init or ephemeral containers. The release image replaces that container's
image, and every other field is applied as written: environment, probes,
resources, security contexts, pull secrets, affinity and volumes. Creating the
environment refuses a manifest that breaks these rules, so a binding that is
stored can be planned.

A binding may also set a literal `container`. The release image then replaces
that container only. The named container must appear once among the
containers. Init containers and sidecars are applied as written, but each must
be pinned by `@sha256:` digest. The credential rules below apply to every
container. GitOps watches set `manifest` and `container` from a workload
declared in Git; see [image automation](image-automation.md#declare-the-workload).

A binding without a `manifest` cannot take an OCI image release: there is no
reviewed Deployment to put the image in. A binding for a manifest bundle has
only `ref`, `namespace`, and `resource`, so planning an image release over one fails with `the binding has no inline
"manifest"`. Planning errors for an inline manifest give the YAML decoder's
line and types, never a value from the manifest.

The manifest is stored with the environment and returned by the catalog, so it
must not hold a credential. A container environment variable with a literal
`value` is refused when its name, lower-cased, contains `apikey`, `api_key`,
`authorization`, `credential`, `dsn`, `passphrase`, `passwd`, `password`,
`private_key`, `secret` or `token`. Names ending in `_dir`, `_file`, `_host`,
`_id`, `_name` or `_path` say where or which a credential is, so they may be
literal: `REGISTRY_CREDENTIAL_HOST`, `API_TOKEN_FILE`. Use
`valueFrom.secretKeyRef` for the credential itself. Labels and annotations
whose keys match the same rule are refused.

For a rolling Kubernetes manifest bundle, configure one `kubernetes` target
with literal `ref`, `namespace`, and `resource` such as `deployment/app`.
Register the bundle with kind `ARTIFACT_KIND_MANIFEST_BUNDLE` and stage the
multi-document YAML as described below. Put its artifact ID in the release
with role `app`. The bundle must contain the named Deployment, StatefulSet,
or DaemonSet and pin every container and init container image by digest.
It can also include Services, ConfigMaps, ServiceAccounts, PersistentVolumeClaims,
Ingresses, NetworkPolicies, HorizontalPodAutoscalers, and PodDisruptionBudgets
in the binding namespace. Omit the namespace to inherit the binding. Use
Kubernetes Secret references for sensitive values. A literal `config.cluster`
can select an operator-registered cluster for an OCI image, manifest bundle,
or chart. The reviewed plan pins the registered namespace UID. See the
[cluster registration guide](multi-cluster.md#reviewed-v1-cluster-bindings). Rollback reapplies the
prior bundle. Objects omitted by that bundle are retained.

For a packaged Helm chart, register the `.tgz` with kind
`ARTIFACT_KIND_HELM_CHART` and use the same Kubernetes binding. Set a literal
`releaseName` to override the default workload name. The chart uses its
packaged values and dependencies. Rendered objects must meet the same scope
and digest rules as manifest bundles. Rollops records both the archive digest
and the rendered manifest digest, and refuses apply if rendering produces
different bytes. Rollback reapplies the earlier admitted manifest snapshot.

Set a literal `healthCondition` such as `Available` to require a named
`status.conditions` entry in addition to normal workload rollout readiness.
The value appears in the reviewed plan. Verification requires the condition
to be present and `True`. The migration preview carries this option forward
for pinned images, manifest bundles, and packaged charts.

For a manifest bundle or Helm chart, set `config.prune` to
`{"literal":"true"}` to review removal of supporting objects omitted from the
new release. Plans with removals require approval and perform the exact
cleanup during promotion. See [reviewed pruning](kubernetes-sources.md#reviewed-pruning-in-v1).

To use a canary bake, supply `canarySteps` on a target that supports health
observations when creating the environment, then plan with `--strategy canary`.
For example, set `[{"weight":25,"pause":"120s"},{"weight":100}]` for a
two-minute bake followed by the final health gate. Weights must increase and
end at 100. Rollops applies the workload once, then checks health at each
configured stage. When the target declares checks (Prometheus metrics, an HTTP
or TCP probe, or a smoke command), they run at the end of every step's bake,
and only a pass raises the weight: a failure at 50% never reaches 100%. Traffic routing is outside this bake mode. An admitted
bake resumes from its saved step after a daemon restart. The deploy command
works in process and
waits until the deployment reaches verification. If interrupted locally,
repeat the same deploy command and plan hash to resume the bake.

For rolling file deployments, bind one `ssh` or `ftp` target with literal
`ref`, `host`, and destination `deployPath`. Optional settings include
`port`, `user`, and a separate `stampPath`. SSH requires a pinned
`hostKey` and a `privateKeyPath` secret reference. FTP uses a `password`
secret reference. Configure those entries as `{"secret": "secret-name"}`
using the Rollops secret provider.

A Target v1 plugin can also deploy a file. Set the target driver to
`plugin` and supply literal `ref`, `binary`, and `sha256` values. Use the
installed filename for `binary` and the installer’s lowercase hex pin for
`sha256`. Rollops resolves the name in the operator-managed plugin directory
(`ROLLOPS_PLUGIN_DIR`, default `~/.rollops/plugins`). Register the release
artifact as `ARTIFACT_KIND_FILE`. Plugins must declare and report the
`file-artifact` capability. Plugin release files can be up to 3 MiB.

Set `ROLLOPS_ARTIFACT_ROOT` to an absolute, operator-managed staging
directory in the process that runs the deployment. Stage a regular file
under `$ROLLOPS_ARTIFACT_ROOT/<project-id>/`. Register it with the appropriate
artifact kind, a locator such as `file:build/app.bin` relative to that
project directory, and its SHA-256 or SHA-512 digest. Use the artifact ID
with role `app` in the release. A staged file can be up to 16 MiB.

Planning and apply each check the staged digest. A changed or missing file
invalidates a pending apply. Plans and events show identifiers and digests.
Rollops retains the verified bytes in its deployment store so rollback can
restore a prior promoted file after the staged copy is removed. Stage only
deployment artifacts suitable for retention in that store. Verification checks
the target's digest stamp and health. Deployments run with the existing policy
and approval gates. An enforcing OCI signature policy also blocks staged deployments that lack an applicable signature verifier.

```sh
rollops plan "$env_id" --release "$release_id" --strategy rolling --output json
rollops plan show "$plan_id"
# If required, a separate authorized reviewer runs this command.
rollops review "$plan_id" --plan-hash "$plan_hash" --decision grant
rollops deploy "$env_id" --plan-id "$plan_id" --plan-hash "$plan_hash"
rollops status "$deployment_id"
rollops verify "$deployment_id"
rollops promote "$deployment_id"
rollops history "$env_id" --output json
rollops timeline "$deployment_id" --output json
```

Choose `--strategy direct` for a single full cutover through the selected
Target v1 driver. Rollops plans, applies, and verifies the immutable release
through the same policy gates. The target still controls how the artifact is
installed. The migration preview maps a v0 `blue-green` declaration without
traffic routing or steps to `direct`, retaining full-cutover risk weighting.

Set `plan_id` and `plan_hash` from the plan's `id` and `hash`. The
`deploy` command waits through apply, then prints the deployment and its ID.
Verification and promotion are explicit steps. Waiting requires deployment
read permission in addition to apply permission. A daemon continues an
admitted deployment if the CLI disconnects. Use `diff` with the same arguments
as `plan` to preview and record a proposal. Environment rollback uses the
latest visible deployment and applies the service's rollback checks. A
reviewed restore can proceed when the live fingerprint matches the deployment
being rolled back or its reviewed baseline. A different live fingerprint
returns a conflict. The daemon resumes a rollback interrupted before an
outcome was recorded and finishes verification if the reviewed baseline is
already live. A recorded rollback failure waits for an explicit retry.

If target health or a declared check is inconclusive during a canary, Rollops
pauses at the current weight and records the reason on the deployment
timeline. While it holds, the daemon measures again at the step's interval
(its bake time, at least a minute, at most half the limit): a pass resumes
the same step with a fresh bake, never the next weight; a failure fails the
deployment at once; an unclear reading keeps holding. You can also use
`rollops resume "$deployment_id"`, which starts a fresh bake for the current
step and clears the deadline.

An inconclusive pause has a time limit, 10 minutes unless the target sets
another. It counts from the first unclear reading: a pass that does not
survive the fresh bake keeps that start, so flapping cannot extend it. If the
checks have not cleared and nobody resumed by then, the pause
counts as a failed check: the deployment fails with cause `canary-unclear`,
and a reviewed automatic rollback restores the previous release. A late
resume fails it too. There is no way to switch the limit off; a canary must
not hold part of the traffic indefinitely on evidence nobody can read. A
pause you set yourself with `:pause` never expires.

Set the limit per target with `"canaryInconclusiveTimeout": "1800s"` next to
`canarySteps` in the create-environment request, between `60s` and `86400s`.
One minute is the longest single check, so one full round always fits.
Environment reads show the effective limit, the default included. A plan
that uses a set limit lists it as `strategy.canary.inconclusiveTimeout`, and
the deployment keeps the value it was admitted with.

While a canary is paused, `rollops deployment status` and the dashboard show
why it holds and until when: `canary_hold.unclear`, `canary_hold.fails_at`
and a one-line `canary_hold.summary`. A pause from before v1.5.0 shows
"paused before 1.5, no time limit": it has no deadline and is not ended by
the upgrade.

To opt in to automatic rollback, create a canary, rolling, direct, or blue-green plan with
`--automatic-rollback true` (HTTP `automaticRollback`, gRPC and MCP
`automatic_rollback`). The caller needs `rollouts.plan` and
`rollouts.rollback`. The plan must include a distinct, previously promoted
release. Its hash binds the automatic rollback setting and the exact restore
operation. Grant its strategy worker `rollouts.rollback` for the intended
target in `ROLLOPS_POLICY_FILE`. Bind `system:rolling-rollback` for rolling
and direct plans, `system:canary-rollback` for canary plans, or
`system:blue-green-rollback` for blue-green plans. For example:

```yaml
roles:
  - name: checkout-canary-rollback
    grants:
      - perm: rollouts.rollback
        env: prod
        targetRef: checkout/prod/app
bindings:
  - subject: system:canary-rollback
    roles: [checkout-canary-rollback]
```

A definitive failure in target health, a named HTTP, TCP, or smoke command check, or
Prometheus analysis can start the restore. Rolling, direct, and blue-green
plans run these checks after apply. Blue-green automatic rollback restores
the unexposed candidate and requires the original reviewed Gateway route
and workload topology. If promotion has started, retry promotion or initiate
a reviewed rollback. The daemon retries an inconclusive observation. A passing result
awaits explicit promotion, which checks the release again. Use the deployment
status and timeline to check the outcome after apply.

The worker checks the environment revision, target state, policy, and reviewed
baseline before writing. Rollops verifies the restored release before marking
it rolled back. The daemon resumes a pending rolling check or a recorded
failure on restart.

### HTTP verification

Set `ROLLOPS_HTTP_PROBES` on the daemon and on any in-process CLI that plans
or admits deployments. It is a JSON object mapping names to exact,
credential-free HTTP(S) URLs, for example
`{"checkout-ready":"https://checkout.example.com/ready"}`. In a v1
create-environment request, a target can declare:

```json
{
  "httpProbe": {"endpoint": "checkout-ready", "expectStatus": 200, "timeout": "2s"}
}
```

The probe uses a GET and compares the response status. It follows no
redirects and reads no response body. The timeout defaults to 5 seconds and
can be set up to 10 seconds. An unexpected status fails the check. A
connection failure or timeout yields an inconclusive result. Either result
blocks promotion, and `rollops verify` records the verdict.

At the end of each canary step's bake, an unexpected status fails the rollout.
A reviewed automatic rollback can then restore the previous release. An
unavailable probe pauses the rollout, and resuming starts that step's bake
again.

Planning records a digest of the resolved probe without contacting the
endpoint. An endpoint change before apply invalidates the plan. Verify and
promote use the admitted snapshot. Public evidence includes the status and
verdict. The endpoint remains operator configuration.

`rollops migrate config` translates `spec.rollback.healthCheck.http` when
exactly one operator endpoint matches and the timeout is supported. It
emits the probe name and expects HTTP 200. Review losses for unmatched or
unsupported checks.

### TCP verification

Set `ROLLOPS_TCP_PROBES` on the daemon and on any in-process CLI that plans
or admits deployments. It maps endpoint names to a host and numeric port,
for example `{"checkout-port":"checkout.example.com:8443"}`. Add
`"tcpProbe": {"endpoint": "checkout-port", "timeout": "2s"}` to a target
in the v1 create-environment request.

The check opens and closes one TCP connection. The timeout defaults to 5
seconds and can be set up to 10 seconds. A refused connection fails the
check and can trigger a reviewed canary rollback. A timeout or resolution
failure is inconclusive and pauses the canary at its current step. Both outcomes
block promotion.

The plan records a digest without opening a connection. Changing the
endpoint before admission invalidates the plan. Verification and promotion
use the admitted snapshot and keep the address out of public evidence.
`rollops migrate config` translates `spec.rollback.healthCheck.tcp` if
exactly one operator endpoint matches and the timeout is supported.

### Prometheus verification

Set `ROLLOPS_PROMETHEUS_URL` on the daemon and on any in-process CLI that
plans or admits deployments. Use the same credential-free HTTP(S) base URL
in each process. The target binding in the v1 create-environment request
can then include this check.

```json
{
  "prometheus": {
    "metrics": [{"name": "failureRate", "query": "checkout_request_failure_ratio", "aggregation": "max"}],
    "condition": "failureRate < 0.02",
    "interval": "5s",
    "count": 3,
    "failureLimit": 1
  }
}
```

A check accepts up to eight named instant queries and ten samples with up to
30 seconds of total sampling delay. A count of zero uses one sample. The
condition is a CEL boolean over the named metrics. Multi-series vectors need
an explicit `min`, `max`, `sum`, or `any` reduction. Keep credentials out of
queries and expressions.

Planning records a digest of the check and endpoint without querying the
provider. A change before apply invalidates the plan. After each canary step's
bake, Rollops uses the admitted check snapshot before raising the weight or
entering verification. Missing or unusable observations pause the canary and
record the reason. Resume restarts that step's bake and checks again. Verify and promote also use
the admitted check snapshot. Failed or incomplete measurements block
promotion, and `rollops verify` records the verdict. Environment reads show
whether a check is configured. Plans, environment reads, and verification
output omit queries, conditions, and the endpoint.

`rollops migrate config` translates existing built-in Prometheus analysis when
its endpoint matches `ROLLOPS_PROMETHEUS_URL` and its check fits the v1 bounds.
The local preview includes the queries and condition needed to register the
environment. Review these as with the source configuration. Credential-bearing
endpoints and checks outside the supported bounds are reported as migration
losses.

### Metric plugin verification

Use a `metricPlugin` check with a scalar `metricprovider` plugin such as
CloudWatch or Datadog. Register the provider in `ROLLOPS_METRIC_PROVIDERS` on
the daemon and on any in-process CLI that plans or admits deployments.
Plugin settings from earlier rollout configs can be translated with
`rollops migrate config`. An existing rollout with an unreviewed metric plugin
can be rolled back, and the next deployment must bind the plugin through a
reviewed plan.

```json
{
  "checkout-metrics": {
    "path": "/opt/rollops/plugins/datadog",
    "sha256": "<64 lowercase hex characters>",
    "environmentId": "<catalog environment ID>",
    "targetRef": "checkout/dev/app"
  }
}
```

Set `path` and `sha256` to the installed executable and its verified checksum.
Allow the plugin's credential variables by name with
`ROLLOPS_PLUGIN_ALLOWED_ENV`. For Datadog, set `ROLLOPS_PLUGIN_ALLOWED_HOSTS` to
include `api.datadoghq.com:443`, as declared by its manifest. This setting
validates manifest declarations. Configure runtime egress limits separately.
Each provider alias is scoped
to one catalog environment and target ref. The target binding can then include
a check such as:

```json
{
  "metricPlugin": {
    "provider": "checkout-metrics",
    "metrics": [{"name": "failureRate", "query": "avg:checkout.request.failure_ratio{env:dev}"}],
    "condition": "failureRate < 0.02",
    "interval": "5s",
    "count": 3,
    "failureLimit": 1
  }
}
```

Use either `metricPlugin` or `prometheus` for the target binding. Plugin checks
use the same sampling bounds and CEL conditions as Prometheus. Each plugin
query returns a single number. Planning records a digest without launching
the plugin. Registration changes before admission invalidate the plan.
Verification checks the executable against the admitted pin. Environment
reads show whether the check is configured and omit the query, condition,
and plugin registration. Missing readings block promotion.

For an existing pinned scalar plugin check, run
`rollops migrate config <file> --metric-plugin-provider <alias>`.
The preview includes the v1 check and the provider alias, target ref, and
checksum for registration. Add the executable path and the environment ID
after creating the catalog environment.

Use `get <id>` or `list <project-id>` with `environment`, `artifact`, and
`release`. `project list` needs no project ID. List commands and timeline
accept `--page-size` and `--page-token`. Pass `--idempotency-key` to replay
a mutation with the same principal and inputs. For file-based mutations, put
`idempotency_key` in the JSON request where the schema supports it.

After adopting the v1 catalog, use `rollops target-history payments/prod/checkout --output json`
to read deployment and earlier rollout transitions in newest-first order. The
same history is available in the dashboard and through
`GET /v1/targets/payments%2Fprod%2Fcheckout/history`, gRPC `ListTargetHistory`,
and MCP `rollops.list_target_history`. The API supports the usual page size
and token. `rollouts.status` scoped to the target covers both sets of records.
To look up a retained rollout when you only have its original ID, run
`rollops target-history --rollout-id <id>`. The equivalent is
`GET /v1/target-history?rollout_id=<id>` or the `rollout_id` argument to
`ListTargetHistory` or `rollops.list_target_history`. Results include the
stored target ref. Missing rollouts and rollouts outside the caller's target
scope both return `NOT_FOUND`.
A grant scoped to a deployment's environment can read transitions for its
reviewed binding. Rows preserve the phase, actor, and timestamp and identify
either the v1 deployment or the original rollout. Free-form provider notes
stay in storage. Use `rollops timeline` for detailed events for one deployment.
The dashboard summary applies the same status permission to deployments and
the corresponding drift rows before calculating counts. Readers with a grant
scoped to an environment see activity for its reviewed bindings.

To review a v1 plan in the dashboard, enter its `pln_` ID under **Review a
deployment plan**. The resulting `/ui#plan=<id>` link opens the same plan for
another authorized operator. The dashboard shows the operations, policy, and
exact plan hash. Approval or rejection records the authenticated reviewer's
answer through the same catalog operation as the CLI. Rejection requires a
reason, and applying remains a separate operation.

The target detail shows the same `dep_` ID as the deployment API and CLI.
Choose **Verify deployment** to run the catalog checks and see the verdict
and verification run ID. Verification uses the deployment's scoped promotion
permission. **Promote** is a separate action.

`--output json` writes one JSON result to stdout. A success returns a catalog
resource or page. A failure returns an `error` object with `code` and
`message`, and can also include `resource_id`. Diagnostic messages go to
stderr.

| Exit code | Meaning |
| --- | --- |
| 0 | Success |
| 1 | Connection, interruption, or system failure |
| 2 | Invalid input, missing resource, unsupported configuration, stale plan, or state conflict |
| 3 | Authentication, authorization, or policy block |
| 4 | Plan approval required |
| 5 | Verification failed |
| 6 | Deployment execution failed |

### Named smoke commands

Register commands in `ROLLOPS_SMOKE_COMMANDS` on the daemon and on each
in-process CLI that plans or runs those checks. Each entry supplies an absolute
executable path and its exact arguments. For example, register
`{"checkout-smoke":["/opt/rollops/checks/checkout"]}` and configure the target:

```json
{
  "commandCheck": {"command": "checkout-smoke", "expectExit": 0, "timeout": "5s"}
}
```

Rollops runs the operator's command through the existing command confinement
policy. The default timeout is 10 seconds, with a maximum of one minute.
Use operator-managed executables and keep credentials out of arguments. The
reviewed plan and stored deployment record carry a digest of the command
configuration. A change to the registration requires a new plan before
admission. After admission, verification pauses or withholds promotion if it
cannot resolve the reviewed registration. An unexpected exit fails the check
and can trigger reviewed automatic rollback during a canary.

`rollops migrate config` translates `spec.rollback.smokeTest` when its argv
matches exactly one registered command. The migration preview returns the
registration name and expected exit code.

It also translates `spec.rollback.healthCheck.command` when its argv matches
exactly one registered command and the rollout has no separate smoke test. The
check expects exit code zero and preserves a supported timeout. A config with
both command checks reports a loss so the operator can review how to combine
them.

### Reviewed database hooks

Put named hooks in the v1 release request. The release fingerprint covers
each hook name, timeout, and its migration timing and compatibility settings.

```json
{
  "database": {
    "forward": {"command": "checkout-expand", "timeout": "60s"},
    "reverse": {"command": "checkout-reverse", "timeout": "60s"},
    "when": "pre-deploy",
    "backwardCompatible": true
  }
}
```

Register each command for its exact target ref in the operator's
`ROLLOPS_DATABASE_HOOKS` JSON object. Use an absolute executable path and
operator-managed code. Keep credentials out of argv and provide database
credentials via the existing confined environment allowlist.

```json
{
  "checkout-expand": {"checkout/prod/app": ["/opt/operator/checkout-schema", "expand"]},
  "checkout-reverse": {"checkout/prod/app": ["/opt/operator/checkout-schema", "reverse"]}
}
```

For a Git-declared release, put the same `database` object under `release`.
It names one forward hook and can name one reverse hook. Each command must
be registered for the watch's exact target ref when the watch reads the
declaration, even if the release is already in the catalog. The hook's
executable and arguments come from the operator registry. Upgrade rollopsd
before adding `release.database` to a watched file.

Set `ROLLOPS_DATABASE_HOOKS_REQUIRED` to require a forward hook and its timing
for an exact target ref. For example, the following requires the registered
`checkout-expand` hook before deployment on one target.

```json
{
  "checkout/prod/app": {"command": "checkout-expand", "when": "pre-deploy"}
}
```

The watch refuses a declaration that omits the required hook or changes its
name or timing. Deployment planning checks the same requirement for every
catalog release. If a target has no requirement and its promoted release
carried a forward hook, the plan shows `database.forward.command` changing
from the old command to `(none)` when the next release drops it. A forward hook
is scored as a schema change. Automatic rollback requires a reverse hook if
the forward hook is declared incompatible.

Hooks are part of the release fingerprint. Publish a new version to change
the hooks of a registered release. Each project reserves a version for one
release, even if the image and source commit stay the same.

Plans and deployment records carry the registration name and digest. Changing
a registration makes a saved plan stale before apply can change the target or
database. Commands use a five-minute default timeout and a maximum of 30 minutes.
A `pre-deploy` forward hook completes under the target lease before target
apply. A `post-promote` hook runs after the promotion gates and any reviewed
traffic changes, before Rollops records promotion. Once the post-promotion
hook starts, retry promotion or initiate a reviewed rollback. An interrupted
pre-deploy hook blocks target execution. Recovery marks the deployment failed
if target apply had yet to start.

Every hook keeps the target lease while it runs: Rollops renews it when the
hook starts, every half lease period, and once more when it returns. If the
lease is lost anyway, Rollops records only the hook's own result and changes
nothing else; the next promote, rollback recovery or deployment carries on
from there. A hook that ended by itself with an error may run again at once.
A hook that did not end by itself may still be at work in the database: one
stopped at its timeout or because its caller went away (Rollops then kills the
command and every process it started, but the database may still finish the
statement it was sent), or one whose Rollops process stopped or lost the
target. Rollops does not start such a hook again, and refuses a new
deployment on the target, until its timeout plus one lease period has passed:
the error `DATABASE_HOOK_RUNNING` says until when. If you know the earlier run
has ended, say so with `confirm_database_hook_ended: true`:

- on the promote or rollback request of the deployment whose hook it is, with
  a `reason`
  (`rollops deployment promote <id> --reason "…" --database-hook-ended=true`);
- on the apply request of the next deployment, with `detail` as the reason
  (`rollops deploy --plan-id … --plan-hash … --detail "…" --database-hook-ended=true`).
  This is the way when the deployment whose hook was interrupted has failed
  and can no longer be promoted or rolled back. A scheduled apply cannot
  confirm.

`DATABASE_HOOK_RUNNING` names the open run (`run ro-…`) once it has an id. To
confirm exactly that run, send its id as `database_hook_run_id` with the
confirmation (in the CLI, `--database-hook-ended=<run id>` instead of `true`).
If the open run is another one by then, the request is refused with
`DATABASE_HOOK_RUN_CHANGED`, which names the open run, and nothing is
recorded: look at that run before confirming it. A run id without a
confirmation is invalid. A confirmation without a run id applies to whichever
run is open, as before. A run interrupted under v1.5.0 gets its id when
recovery first sees it; until then the refusal names none, and a confirmation
that names a run is refused.

An older rollopsd does not know `database_hook_run_id`. It ignores the field
and confirms whichever run is open, as a confirmation without a run id does.
Upgrade the daemon before you rely on the run id.

Only a person or CI may confirm; an agent's confirmation is refused whatever
its role, and MCP does not offer it. The person and the reason are recorded
with the interrupted hook's run and in the audit, and the confirmation is part
of what an idempotency key stands for. A confirmation says only that the
earlier run has ended, not what it did: the deployment that follows still runs
its own hooks, each under its own `ROLLOPS_DATABASE_OPERATION_ID`, so a
command must recognise a change that the interrupted run may already have
made. If a command starts external work, name that work with the operation ID
or wait for it to finish before the command returns. After an interrupted
pre-deploy hook, rerun it through a new deployment with a new operation ID.
A hook that started under v1.5.0 recorded no start time; its window
counts from the deployment's last change before recovery, with the longest
timeout a hook may have, and the error says that no start time was recorded.
A deployment whose post-promote hook has no confirmed outcome also blocks new
deployments on its target until it is promoted or rolled back; a confirmation
at apply does not lift that.

The operator's command must persist `ROLLOPS_DATABASE_OPERATION_ID` with the
database change and return success when the same operation has already completed.
A reverse hook receives `ROLLOPS_DATABASE_FORWARD_OPERATION_ID` when the release
has a forward hook. It must handle a forward change that may have completed
before Rollops received confirmation. Commands must also recognize a schema
version already in effect when deploying the same release again. Register only
commands with these guarantees. Rollops records command completion independently
from workload apply and keeps subprocess output private.

Rollback requires a reviewed reverse command after an incompatible forward hook
has started, and runs it before restoring the workload or routing to the previous
release. With `backwardCompatible: true`, Rollops can restore the workload first
and runs any reverse hook before verifying the restored release.

`rollops migrate config` translates `spec.database` and its `spec.rollback.database`
fallback when each effective command matches exactly one registration for the
target. The preview produces the named release fields.

### Reviewed Gateway traffic

An inline Kubernetes image deployment can use a reviewed HTTPRoute for canary
or blue-green delivery. Set the following fields on its environment target.

```json
{
  "gatewayTraffic": {
    "route": "checkout",
    "stableService": "checkout-stable",
    "canaryService": "checkout-canary"
  }
}
```

Create the route and both Services in the workload namespace and use the same
Kubernetes context for the target and the route. Create the canary Deployment
with a positive replica count before planning. Its pod labels must match the
canary Service. Use disjoint selectors for the stable Service and the canary
Deployment. Keep the Deployment selector and pod labels intact across releases.

Each managed rule must address exactly the two local Services. Initialize its
stable weight above zero and its canary weight to zero before each new deployment.
Rollops rejects rules that can bypass the managed weights, such as a filter
that mirrors requests. A Gateway controller must be installed and configured to
serve the route.

Planning records the HTTPRoute identity, observed generation, original weights,
and workload topology. Apply rechecks them before changing the workload.

- With `--strategy canary`, each step patches both weights and a retry
  receipt together, then starts its bake after confirmation.
- With `--strategy blue-green`, apply and verify keep traffic on stable.
  Promotion runs the deployment gates and governance before a single
  conditional patch shifts all managed traffic to the candidate. A retry
  observes the previous intent and verifies again before completing promotion.
  If a cutover reply is lost, retry promotion or roll back to the reviewed
  baseline.

Rollback restores the exact reviewed weights before restoring the previous
compatible workload. Move traffic back to a stable release through your
Gateway handoff procedure before planning the next deployment.

`rollops migrate config` translates the built-in `spec.trafficRouting` when it
uses an inline Kubernetes image and the workload namespace and context.
Routed blue-green uses one promotion-time cutover and accepts no steps.
Use `blue_green` in a GitOps `DesiredRelease`.

### Reviewed feature flags

A target can manage exposure for one flag on the same deployment plan.
Configure the target with a named provider registration and the intended stage.

```json
{
  "featureFlag": {
    "provider": "checkout-prod",
    "key": "checkout_v2",
    "environment": "prod",
    "at": "both"
  }
}
```

Set `at` to `step`, `promote`, or `both`. Steps require a canary. Their
reviewed weights set the flag's percentage and each bake starts when Rollops
confirms the update. Promotion sets full exposure when the configuration
includes `promote`. Verification checks that the current state still matches
the recorded flag revision. Reviewed rollback restores the original percentage
and disabled state alongside the reviewed workload baseline.

Register the executable with `ROLLOPS_FLAG_PROVIDERS` on the daemon and on each
in-process CLI that runs the deployment. The JSON object is keyed by provider
name. Each entry supplies `path` (absolute executable path), `sha256` (binary
pin), `environmentId` (the catalog environment ID), `targetRef`, `flag`,
and `environment`. Grant the plugin access to provider credentials through
the host's explicit environment allowlist. Plans record the binding digest,
flag revision and exposure. Executable paths and credentials stay local.

Use a v1 provider built with `ServeReviewedFlagProvider`. It must observe
the authoritative revision and commit conditional writes and idempotency
receipts atomically. Rollops reuses the saved request when the provider's
response is lost. An external edit invalidates the plan before apply or
blocks further changes after admission.

Provider authors can run `flagconformance.RunReviewed` from
`go.klarlabs.de/rollops/pkg/flagconformance`. Supply a disposable backend and a
factory that can reopen the provider against that same backend. The checks
exercise the exposure range and restoration, stale revisions, competing
writers, restart replay, mismatched idempotency keys, and cancelled updates.

Choose a provider that advertises both `inspect_flag` and
`apply_reviewed_flag`. Its backing service must check the expected revision and
store the replay receipt atomically with the update. See the
[provider guide](feature-flags.md#upgrade-a-rolloutconfig-deployment) for
compatibility with the published plugins.

When converting a configuration, pass `--feature-flag-provider checkout-prod`
and `--feature-flag-sha256 <hex>` to `rollops migrate config`. Use the 64
lowercase hex characters of the reviewed executable's SHA-256 digest. The
preview keeps the flag coordinates and stage, and uses the supplied digest
in `flagProviderRegistration`. Complete that registration with the local
executable path and the environment ID returned by catalog registration.

## Watch a v1 release for drift

Set `catalogEnvironmentId` to an existing environment ID in the daemon's
`ROLLOPS_WATCH` entry. The entry's `path` points to a JSON file in the
watched checkout. For example, commit this file as `rollops-release.json`:

```json
{
  "apiVersion": "rollops.klarlabs.de/v1",
  "kind": "DesiredRelease",
  "releaseId": "rel_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003"
}
```

The daemon resolves that immutable release ID within the configured
environment's project. Scope the watch's `rollouts.status` grant to the
environment stage and target ref, and bind it to `system:gitops:<watch-name>`
in `ROLLOPS_POLICY_FILE`. For a watch named `checkout`:

```yaml
roles:
  - name: checkout-drift-reader
    grants:
      - perm: rollouts.status
        env: prod
        targetRef: checkout/prod/app
bindings:
  - subject: system:gitops:checkout
    roles: [checkout-drift-reader]
```

The daemon checks the desired release against the live target on each poll.
It uses live resource or file comparison when the driver declares drift
detection, and the deployment marker otherwise. The SSH and FTP drivers
check immutable release files even when their deployment markers match. A poll can record `drift.detected` or
`drift.resolved` against the environment and log the transition. These events
identify the release and contain hashed fingerprints. An identical
observation produces no new event. Unavailable observations and busy targets
leave the current incident open. Set `"catalogMarkerOnly": true` on a watch
to compare only the deployment marker during polling. Edits that preserve the
marker are invisible to that watch. Reviewed plans and apply still use the
full comparison when the driver supports it.

To repair drift, create a v1 plan for the declared release and apply the reviewed
plan. If the deployment marker already matches, a repair appears in the plan as
a `manifest.drifted` change. Admission checks the live state again under the
target lease. Create a fresh plan if drift appeared or cleared after review.

A catalog watch defaults to `"catalogMode": "alert"`. Use `detect` to record
drift events without logging each transition, or `off` to disable the watch.
To let the daemon repair drift, set `"catalogMode": "reconcile"` on the
watch entry. Grant its system principal `rollouts.plan`, `rollouts.apply`,
and `rollouts.promote` for the same environment and target.
The optional `strategy` field in the desired release defaults to `rolling`.
Set `"strategy": "direct"` for a single full cutover.
Set `"strategy": "canary"` to use the environment binding's reviewed
canary steps. The daemon saves bake progress and resumes it after a restart.
Promotion uses the same scoped gates after the final bake.

Set `"automaticRollback": true` in the desired release to request a reviewed
restore if the candidate definitively fails verification. The plan must pin a
distinct, promoted v1 release that matches live state. The watch also needs
`rollouts.rollback`, and the associated strategy principal needs its own
scoped rollback grant. When migrating a RolloutConfig with `spec.rollback.auto`
and `spec.verification` set to `full` or `shallow`, pass `--automatic-rollback true`
to include this option in the plan and the generated `DesiredRelease`. Establish
and promote a v1 baseline before applying a candidate with automatic rollback.
Review a fresh repair plan if the declared release is already the promoted
baseline and no distinct restore is available.
Any approval required by policy still applies to the complete plan. After
rollback, the watcher keeps the failed plan attached to that desired release
even if the observed fingerprint changes. Commit a new release to change the
desired state, or review a manual v1 plan to recover.

To start a watch only after a reviewed scheduled rollout, set
`activateAfterDeployment` in the desired release to its v1 deployment ID.
The scheduled plan must belong to the same environment and release.
The watch waits for verified promotion before observing or repairing the
target, including after a daemon restart. When Git declares a different
release, remove the old activation ID or replace it with the ID of the new
release's scheduled deployment.

Use `dependsOn` to list prerequisite target refs in a `DesiredRelease`.
The watch waits until each target's current v1 deployment is promoted.
Grant the watch's system principal status access to each prerequisite.
A newer unverified deployment pauses dependent watches until it is promoted.
The watcher holds the prerequisite target leases during the dependent check
and repair. Keep the dependency graph acyclic.

Use `catalogBatch` to watch multiple desired release files in one repository
revision and dry-run target admission before any of the batch applies.

```json
[
  {
    "name": "checkout",
    "url": "https://github.com/example/checkout-deployments",
    "branch": "main",
    "catalogMode": "reconcile",
    "catalogBatch": [
      {"path": "web.json", "environmentId": "<web environment ID>"},
      {"path": "assets.json", "environmentId": "<assets environment ID>"}
    ]
  }
]
```

Each member has its own environment ID and repository-relative file path.
Members can override `catalogMode` and `catalogMarkerOnly`. The existing
`system:gitops:checkout` principal needs scoped permissions for each member.
Every declaration must load successfully. A dry-run failure on a `reconcile`
member holds the batch before apply. Set `"continueOnFailure": true` in a
desired release to let the other members proceed when that target refuses
admission. The member still goes through normal planning and apply checks.
`alert` and `detect` members observe drift. Successful dry-runs allow each
member to proceed through its own dependencies, scheduling, and approvals.

Set `imagePolicy` on an active `DesiredRelease` to propose an update to an
existing immutable OCI release for the same project and repository. The
operator configures registry access and the watch writes the new `releaseId`
through Git. See [v1 image automation](image-automation.md#v1-desiredrelease-watches)
for the policy, registry scope, and writeback settings.

Reconciliation creates one plan for a drift incident. It uses the same
plan, admission, approval, and verification checks as an interactive
deployment. A repair waits while another deployment owns the target or
is awaiting verification. The incident timeline includes
`reconcile.started` and the repair's outcome. A repeat poll or daemon restart
uses the existing plan. If it expires before admission, the daemon records one
`reconcile.failed` event with reason `plan_expired` and leaves the drift
incident open. Use `rollops timeline <plan-id>` or
`GET /v1/deployment-plans/{id}/events` to inspect the failed plan. Pass the
plan ID in `plan_id` when using `ListDeploymentEvents` over gRPC or
`rollops.get_timeline` over MCP. If drift persists after expiry or a stale plan,
review a fresh v1 plan to repair the release.

## Risk-based approval

Set `approvalRiskThreshold` on a v1 environment target to require human
approval when the plan's risk score reaches the threshold. Use a value greater
than zero and at most one. A plan records `rollout_risk` as a policy reason
and binds the approval requirement to the plan hash. Apply also evaluates the
live policy. Existing approval rules still apply.

Set `approvalRiskHistory` to include recent rollback transitions for the same
target ref, including transitions recorded before adopting the catalog.
When enabled, omitted fields use a `lookback` of 10 records, a `weight` of 0.15,
and `maxFailures` of three. A plan with a contributing rollback records the
`recent_rollbacks` factor. Apply reevaluates the history through the same gate.

Set `approvalRiskCondition` to the name of a CEL rule in the operator's
`ROLLOPS_RISK_CONDITIONS` JSON object. Set the registry in whichever process
plans and applies releases. For example, `{"checkout-sensitive":"recentFailures > 0"}`
registers a rule that requires approval when rollback history contributes a
recent failure. A true rule requires approval even below the configured risk
threshold. With a rule and no positive threshold, every rollout requires
approval, matching the original sensitivity-only policy. Plans bind the exact
registered rule by digest. An altered or missing registration requires a new
plan. The expression stays in operator configuration.

## Inspect state before upgrading to v1

Run `rollops migrate state /path/to/rollops.db` with a local database or its
SQLite backup. The command reads the original schema and committed WAL data
without applying migrations. It reports unfinished original rollout IDs,
including those awaiting approval, and queued original schedules. It omits
saved manifests and notes. `execution_ready` is true once both lists are empty.
Back up the database and stop the previous daemon from admitting work.
Use the previous release to settle unfinished rollouts and run or cancel
queued schedules. Check the inventory again against the final snapshot.
Both the v1 daemon and the in-process CLI refuse to migrate or open the
database for execution while these entries remain. The offline inventory
command remains available.

Before starting the daemon, replace executable `ROLLOPS_WATCH` entries
with an explicit `catalogEnvironmentId` or `catalogBatch` and the matching
`DesiredRelease` declarations. Use `catalogMode: off` to suspend a watch during
conversion. Review fresh v1 plans against the translated configuration.
Existing transitions remain available through `target-history`.

## Preview a legacy config migration

The preview carries the `spec.risk` threshold and history into
`approvalRiskThreshold` and `approvalRiskHistory`. V1 release plans score an
artifact rollout as a code change or as a schema change when a forward database
hook is configured. Review the resulting policy in the first
v1 plan. A sensitivity expression migrates when exactly one registered rule
matches and its variables have the same meaning in both workflows. Rules that
use `changeType`, `score`, or `blastRadius` require explicit review because v1
can compute those signals differently.

```sh
rollops migrate config rollops.yaml \
  --version 1.2.0 \
  --source-repository https://github.com/example/checkout \
  --source-revision "$build_commit" > migration.json
```

The command reads a `RolloutConfig` or `RolloutSet` and prints a JSON
`MigrationBundle` to stdout. All three document kinds use
`apiVersion: rollops.klarlabs.de/v1`. The bundle's `kind` identifies it
as a preview. Each `items[]` entry represents one rollout.
Cluster-generated sets use the local registry in `ROLLOPS_CLUSTERS`.
The command runs without a database, daemon, cluster, or image registry
connection. Keep the source configuration as a reference while you register
the resulting environment and the immutable release.

A deployable item requires an explicit target environment that preserves its
RBAC scope (use `prod` for production). A single `spec.environments` entry
can migrate when its name matches `spec.target.env` and it has no promotion
or strategy override. A stage chain requires explicit v1 environment bindings.
Rolling Kubernetes deployments and
health-gated Kubernetes canary bakes also require a namespace and matching
workload. The inline path supports a single-container Deployment. Its container image,
or the effective `spec.target.spec.image` override, must name a repository and
carry a full SHA-256 digest.

For inline manifests with sidecars or supporting objects, pin the effective
images in the manifest, remove any `spec.target.spec.image` override, and copy
the exact inline YAML bytes to a local file. Use `--manifest-artifact` to seal
those bytes as a manifest bundle. The preview checks the bound workload and
namespace and requires the file to match the inline manifest byte for byte.

A rollout using `spec.target.spec.manifestFrom.path` can also migrate as a
manifest bundle. The path must be relative to the rollout file's directory
and stay inside it. The YAML must match the target namespace and workload
and use digest-pinned images. Copy the exact file bytes to the project
artifact staging directory at the same relative path before planning.
The preview includes the artifact digest, byte size, and `file:` locator.

For a single Kustomize rollout, render the overlay in your build and pass
`--manifest-artifact path/to/rendered.yaml` to the migration preview. This
works with `manifestFrom.kustomize` and `kustomize.path`. The preview uses
the rendered bytes and the same scope, image pin, and staging requirements
as a local manifest bundle. Publish a new artifact and release whenever
the overlay changes. The preview does not fetch the overlay or run Kustomize.

For `spec.target.spec.oci` or `spec.target.spec.bucket`, obtain the effective manifest
from an approved source in your build and pass the resulting file through the
same `--manifest-artifact` flag. The preview accepts only the local file and
stores its digest, size, and `file:` locator. Stage those exact bytes before
planning. When the source changes, publish a new artifact and release.

For a single Helm rollout, set the Helm namespace explicitly to the target
namespace. A local `.tgz` referenced by `manifestFrom.helm` can migrate
as-is when it requires no external values, repository, or version override.
For a chart directory, a remote chart, or a chart with values overrides, resolve
the source and package the effective values into a reviewed `.tgz` in your
build. Compare the render of the package against the original render using the
same release name and namespace. Pass `--helm-artifact path/to/reviewed.tgz` to
preview migration of `manifestFrom.helm` or `helm`. The preview keeps the
release name and registers only the local archive digest, byte size, and
`file:` locator. Stage those exact bytes and review the resulting plan.

For a rolling SSH, FTP, or file-artifact plugin deployment, add `--file-artifact path/to/payload`
when previewing a single rollout. Supply the reviewed bytes you intend to
deploy at a path relative to the rollout file's directory. The preview
produces a file artifact registration with its digest, byte size, and
`file:` locator. Copy the exact bytes under
`$ROLLOPS_ARTIFACT_ROOT/<project-id>/` at that relative path. The destination
paths and authentication references come from the rollout. SSH requires a
pinned host public key and a `secret:<name>` reference for `privateKeyPath`.
FTP requires a `secret:<name>` reference for `password`. Use a quoted string
for an explicit port. Without a reviewed release file, the preview reports a
loss and omits the artifact, release, and plan templates.
For plugins, use the absolute path of a binary directly inside
`ROLLOPS_PLUGIN_DIR` and provide its SHA-256 pin. The catalog template uses
the installed name. Move provider-specific options into the operator-managed
installation. Planning verifies the pin and negotiates the plugin's
`FileArtifact` capability.

Supply the HTTPS repository without credentials and the full Git commit
that produced the artifact.
Use `--version` when `metadata.labels.rollops.version` is absent.
For canary bakes, the preview preserves the configured weights and pauses
and makes the terminal 100% step explicit.

For `spec.rollback.auto: true`, pass `--automatic-rollback true` to opt in to
the v1 restore behavior. The generated plan request authorizes an automatic
restore after a definitive failure. Establish a promoted v1 baseline before
creating that plan and review the pinned rollback operations. Custom rollback
triggers still require a migration decision. Automatic
rollback on a GitOps watch can restore a distinct, promoted release. A
same-release repair without a distinct baseline still requires a migration
decision.

The preview emits `items[].gitops` for rollouts with `spec.verification: detect`
or the default verification setting. Their watches use `catalogMode: alert`
to report drift without writing to the target. For rolling or
canary deployments, `full` and `shallow` use `catalogMode: reconcile`. A shallow
watch adds `catalogMarkerOnly: true`. Once you register the release, put its
ID in the `desiredRelease.releaseId` field and commit that desired release
object to the watched Git repository. Point the watch's `path` at that file,
set `catalogEnvironmentId` to the registered environment ID, and copy
`gitops.catalogMode` and `gitops.catalogMarkerOnly` (when present) to the
watch entry. The watcher plans and admits repairs through the v1 GitOps
service using its scoped system identity and the usual approval policy.
The desired release template includes the deployment strategy. If the
preview reports `gitops.requiresScheduledDeployment`, review and queue the
returned plan with its scheduled start, then put the resulting deployment ID
in `desiredRelease.activateAfterDeployment` before enabling the watch. A RolloutConfig's
`spec.dependsOn` is carried into `desiredRelease.dependsOn`. Move the
prerequisite targets to v1 and promote them before enabling dependents.
The preview also carries `spec.continueOnFailure` into
`desiredRelease.continueOnFailure`. Put related files in one `catalogBatch`
to retain their shared preflight.

Review `items[].losses` before migrating. An item with losses contains
project and environment names for review. Deployment bindings, artifact
and release templates and the plan template are emitted only for an item with
no losses. The report covers settings such as cluster overrides, Helm and dynamic manifest
sources, traffic routing, promotion stages, risk and rollback settings,
verification overrides, hooks, and original metadata labels. Resolve each
reported loss before enabling execution in v1. For a `RolloutSet`,
apply source and version flags to the set only if those build facts are
shared across its members.

For a loss-free item, create the project using `project.name`, then add
the returned `projectId` to the environment, artifact, and release request
templates. Register the artifact and put its returned ID in
`release.artifacts[0].artifactId`. The resulting JSON files work with the
catalog commands above. Add the new environment and release IDs to the
`plan` template for HTTP or gRPC, or pass them and the strategy to
`rollops plan` to review the resulting operations.
The rendered Deployment is preserved for supported inputs. The typed plan
has its own hash, and its normalized spec can yield a different checksum
than a legacy plan.

### Establish a rollback baseline before changing the workload

For a supported workload already managed by v0, run the migration preview
against the configuration for the currently promoted workload. Supply the
version, source revision, and artifact digest of that workload. Back up
the SQLite database before you first open it with the v1 binary.

Register the current artifact and release using the preview templates.
Plan the release against the migrated environment and review the plan
against the live workload. Leave automatic rollback disabled for this first
plan. Deploy and promote that release through v1 to
record a verified rollback baseline. This step may update target metadata.

Then register the next artifact and release and use the same environment
for the next deployment. After applying it, a v1 rollback can restore the
promoted v1 baseline. The upgrade retains existing v0 history in SQLite.
A promoted v0 record alone cannot serve as a v1 rollback baseline.
