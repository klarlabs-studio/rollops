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
