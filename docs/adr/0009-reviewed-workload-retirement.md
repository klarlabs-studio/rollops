# ADR-0009 — Reviewed workload retirement

- Status: proposed
- Date: 2026-12-06
- Scope: Phase E and Phase G, R4 and R14

## Context

The original Kubernetes `reapOnDelete` setting could remove resources when a
GitOps file disappeared. A v1 watch treats an absent `DesiredRelease` as a
missing declaration. A separate retirement workflow is needed for operators
who intend to remove the running workload. The reviewed pruning operation
during promotion only covers supporting resources omitted from a newer release.

## Decision

Add a retirement operation to the existing v1 plan and policy flow. Its plan
identifies the active deployment, its immutable release, the environment
revision, and the bound target. It records exact live identities and revisions
for objects eligible for removal, as well as objects observed absent or
protected. The planner uses the promoted deployment's saved rendered
inventory and requires the driver-declared v1 `retirement` capability. The
same target contract carries reviewed identities over the plugin wire protocol.
Kubernetes declares the capability only for an owned manifest or Helm binding
to a registered namespace and a supported workload kind. An environment
binding or live selector alone cannot establish deletion authority.

Kubernetes review for an owned manifest bundle or Helm release starts with the
bound workload and the supported namespaced objects in its inventory. Review
checks that manifest claims have an independent lifecycle before admitting
removal. StatefulSets must retain claims both when deleted and when scaled.
Review rejects claim owner references to the StatefulSet or its Pods, including
references left over from an earlier retention policy. The workload is removed
using Kubernetes foreground garbage collection for its native dependents.
Supporting resources use orphan propagation. Persistent volume claims and
cluster-scoped resources require separate ownership and lifecycle decisions. Image-only deployments on pre-existing workloads need a
reviewed ownership binding before the target can offer retirement.

Execution requires approval of the stored plan and reauthorization under the
same target lease used by apply, promotion, rollback, and reconciliation.
The service checks the environment revision, active deployment, destination,
and reviewed live identities before recording retirement intent. It persists
that intent before sending any deletion. Kubernetes uses UID and
resource-version preconditions and confirms removals before recording success.
Recovery can resume the same retirement. Changes or re-creations with a
different UID require a new review. The replacement plan explicitly names the
current pending retirement, binds that reference into its approval hash, and
requires its own approval before taking over the existing fence. Superseded
plans and intent records remain available for audit. Only the current plan
can execute or report completion.

While retirement is active, GitOps, pending schedules, and retries of earlier
deployment operations cannot recreate the workload. Successful retirement
leaves the binding retired until a newly authorized deployment explicitly
reactivates it. The plan binds the completed retirement ID into its hash and
requires independent approval. Admission writes the new deployment and its
reactivation record in the same transaction. The new record changes the
binding's generation, which prevents plans built against the previous
generation from applying. The original deployment and its history remain
queryable.

## Delivery order

1. Review the bound Kubernetes inventory. Cover missing resources, ownership
   mismatch, protected claims, changed destinations, and cancellation.
2. Wire review to the stored v1 plan service and the scoped policy decision.
   Keep the same plan ID, approval, and audit model across entry points.
3. Persist retirement intent and enforce it in admission, watches, scheduled
   deployment, and recovery. Implement conditional Kubernetes removal and
   test partial failure, re-creation, and restart.
4. Expose the reviewed plan and its execution in the catalog transports,
   CLI, and dashboard. Add a live GitOps test that verifies absence alone
   leaves the workload running, then proves reviewed removal and persistence
   through restart. Update the migration report for `reapOnDelete`.

## Affected invariants

INV-001 requires read-only review. INV-004 through INV-006 govern policy,
principals, and shared transport behavior. INV-011, INV-013, and INV-015
require exact plan admission, append-only events, and replay safety.
INV-012 keeps credentials and resource contents out of the preview.
INV-014 governs capability declaration. INV-016 governs migration.

## Amendment (2026-12-27, owner): relinquish a target without deleting it

Status: accepted by the owner on 2026-12-27. Issue: #417.

### Context

Retirement is the only way to end RollOps' responsibility for a target, and it
deletes the workload. Since v1.4.0 a settled target that no watch checks is
reported as unobserved. An operator who hands an object to another owner, or
who wants to keep one object such as a volume claim but stop managing it, can
only leave it unobserved and alerting, or delete it.

### Decision

Retirement gets a second ending, **relinquishment**: RollOps stops managing
and reporting the target, keeps its history, and does not touch the live
object.

- **Its own operation and its own RPCs.** A relinquishment plan has one
  operation of kind `relinquish`. The kind is part of the plan hash that the
  approver confirms. It is planned and executed through new RPCs
  (`CreateRelinquishmentPlan`, `ExecuteRelinquishment`), with a CLI command
  and MCP tools of their own. It is never a field on a retirement request:
  an older server drops a field it does not know, and would then plan a
  deletion. An older server answers the new RPCs with `Unimplemented`.
  `ExecuteRetirement` refuses a relinquishment plan, and
  `ExecuteRelinquishment` refuses a retirement plan.
- **No target call.** Executing a relinquishment writes nothing to the target
  and needs no driver capability. It works for every target kind, including
  objects that retirement cannot cover.
- **Same review and authority as retirement.** It uses the same permission
  (`rollouts.retire`) and the same scoped policy decision point; the policy
  input names the operation, so a policy can allow one and forbid the
  other. A policy that forbids `retire` therefore does not forbid
  `relinquish`; to forbid both, it must name both. It requires approval like every retirement plan. An agent may plan
  a relinquishment, but cannot execute one that no person has approved.
- **Settled targets only.** Execution takes the target lease. It refuses
  while a deployment, pause or rollback is in flight on the target, or while
  a reviewed database hook may still run there. It then records the intent
  as completed in one transaction, so a relinquishment is never pending.
  There is nothing to resume.
- **After it**, the target is fenced like a retired one:
  - deployments, schedules and retries are refused;
  - a watch that still declares the target reports that, and applies
    nothing;
  - drift, the unobserved gauge and the dashboard's drift view leave it out;
  - the dashboard lists it as relinquished, separately from retired;
  - its history and timeline stay queryable.

  The fence records the plan, and the plan's operation kind says which
  ending it was. The retirement record itself gets no new field.
- **Taking it back** uses the existing reviewed reactivation. Its diff is
  computed against the live object, which its new owner may have changed,
  so the approver sees what RollOps would take over.
- **Events** are the existing `DeploymentOperationStarted` and
  `DeploymentOperationCompleted` on the plan, with the operation in the
  metadata, and an audit entry. No new event type.

### Older servers

The order in which servers are upgraded or rolled back must never turn a
relinquishment into a deletion.
- A client that calls a new RPC on an older server gets `Unimplemented`.
- An older server that reads a store written by the new version sees a
  relinquished target as fenced by a completed retirement. It refuses
  deployments there until a reviewed reactivation, and leaves the target out
  of drift. Asked to execute a relinquishment plan, it refuses, because
  `ExecuteRetirement` accepts only the `retire` kind (v1.5.0 included). Its
  dashboard shows the target as retired. That label is wrong, but the
  behaviour is safe.
- This is tested once against the v1.5.0 binary on a store written by the
  new version: execute is refused, deployments are refused, and nothing is
  deleted.

### Not in scope

Changing what retirement deletes, or widening retirement beyond workloads.

### Affected invariants

- INV-001 and INV-011: planning is read-only, and execution admits the exact
  plan.
- INV-004 to INV-006: one policy point, a principal on every mutation, and
  the same behaviour on every transport.
- INV-013: events are append-only.
- INV-015: execution is a replay-safe mutation.
- INV-014 is not involved, because no driver feature is used.
