# ADR-0014 — A declared release names reviewed database hooks

- **Status:** accepted by the owner on 2026-12-27, with both owner decisions
  answered as recommended (see "Owner decisions")
- **Date:** 2026-12-27
- **Spec:** `docs/architecture/rollops-next.md` §12 · ADR-0010 · ADR-0012
- **Invariants touched:** INV-002, INV-005, INV-011, INV-012
- **Decides:** how a release declared in Git carries the reviewed database
  hooks that catalog releases already carry, and what protects a deployment
  when a hook is dropped, changed or interrupted

## Context

ADR-0010 lets Git declare a release by its content, but §1 left database hooks
out: "they are reviewed commands, and adding them belongs in a later ADR". A
service whose v0 config runs a hook loses it when it moves to v1, so it stays
on the cutover `releaseId` form, and image automation cannot move it (#394).
The case at hand is a database backup that must run before every rollout.

Catalog releases already have everything else:

- `release.DatabaseHooks`: a forward and a reverse command name, `when`
  (`pre-deploy` or `post-promote`) and `backwardCompatible`. The hooks are
  part of the release fingerprint.
- `ROLLOPS_DATABASE_HOOKS`: the operator's registry, mapping a command name and
  an exact target ref to argv. argv never comes from a release.
- The plan: `engine.ReviewDatabase` pins the digest of each registration in the
  plan (`database.forward.digest`), and apply refuses a plan whose registration
  changed (`plan.ErrPlanStale`).
- Risk: a forward hook makes the change type `schema` instead of `code`.
- The rollback rule: a plan that asks for automatic rollback is refused when it
  has a forward hook, is not backward compatible and has no reverse hook
  (`deploy.ErrUnsupportedPlan`, `internal/app/deploy/stored.go`).

A related case does not need a hook. The decision on #371 runs migrations as an
init container of the release's own image, and #370 already moves that image
with the release. A hook is therefore for a step that must run **once per
deployment, before any pod changes**. A backup is such a step. An init
container is not, because it runs per pod and again on every restart.

## Decision

### 1. The declaration names hooks; the operator keeps the commands

`DeclaredRelease` gains an optional `database`, in the catalog's shape:

```json
"database": {
  "forward": {"command": "pre-upgrade-backup", "timeout": "11m"},
  "when": "pre-deploy",
  "backwardCompatible": false
}
```

It has one forward and at most one reverse hook, with no list. Only names,
timing and compatibility are in Git. argv, a shell or an image never are. The
existing validation applies: a valid name, a timeout of at most 30 minutes, and
`when` only with a forward hook.

### 2. Admission refuses a name that is not registered

When the watch admits a declaration, every named hook must be registered for
the watch's bound target. Otherwise the watch reports `declaration refused`,
as it does for a signature that does not verify. Plan time still pins the
registration's digest, as today.

### 3. Registration derives the catalog hooks from Git

`Release.Database` is set from the declaration. Because it is part of the
fingerprint, the same content with different hooks is a different release
(INV-002). If the catalog is lost, Git registers the hooks again.

### 4. A target can require a hook (case 1)

Dropping `database` from a declaration is a valid edit, and today nothing
stops it:

- The plan shows `database.*` changes only for hooks that exist. It does not
  compare with the release the target runs, so a release without hooks shows
  no database lines at all.
- The risk falls: the change type goes from `schema` (score 1) to `code`
  (0.5). A plan that needed approval because of its migration may no longer
  need it.

So the operator can require a hook. `ROLLOPS_DATABASE_HOOKS_REQUIRED` maps an
exact target ref to the forward command name its releases must carry, with its
`when`. Admission refuses a declaration for that target that does not name it,
and the plan refuses a release without it (`ErrUnsupportedPlan`, naming the
missing hook). The requirement belongs to the operator, like the commands, so a
Git change alone cannot remove the backup. Independently, the plan gains a line
`database.forward.command` from the current release's hook to `(none)` whenever
a release drops a hook that the target's promoted release had, so the
approval shows the drop.

### 5. Image automation carries hooks forward, but never asserts compatibility (case 2)

`declarationOf` stops refusing releases with hooks. A proposed declaration
copies the current release's `database` unchanged, so the PR changes only
version, locator and revision.

Changing `backwardCompatible` from `true` to `false` in a proposal would not
be cautious. With a forward hook, no reverse hook and `automaticRollback` in
the declaration, the plan refuses the whole deployment. The watch would then
stop the service at every new image. So:

- `backwardCompatible: false` is copied, because it asserts nothing.
- When the current release says `true`, automation **proposes nothing**. The
  status is `awaiting`, with the reason that the current release asserts a
  backward-compatible migration, and only a person can say that about the next
  one.

### 6. Once per deployment, and fail closed (case 3)

The pre-deploy hook runs before the first target write. Any outcome other than
a confirmed completion stops the deployment before any pod changes.

| Case | What the code does today | Test |
| --- | --- | --- |
| The hook exits non-zero | `runReviewedDatabase` returns an error, and `Apply` calls `failProgressive` before `deployOnce`, so the deployment fails with no target write and redacted output. | Redaction and checkpoint are covered by `TestReviewedDatabaseResolvesBeforeExecutionAndRetainsOperationKey`. **Missing:** "a pre-deploy failure leaves the target unwritten and the deployment failed"; `TestStoredDeploymentReviewsAndRunsNamedDatabaseHooks` fails a forward hook only for post-promote. |
| The hook times out (default 5 minutes, at most 30) | `exec.CommandContext` kills the process, and the path is the same as a failure. Work the command started outside the process, such as a Kubernetes Job, keeps running. | **Missing.** |
| rollopsd restarts during the hook | The checkpoint `forward: started` is saved before the run. On the next tick a catalog deployment in `deploying` without stepper progress goes to `recoverInterrupted`, which marks it failed with "target state is unknown". Nothing was written, so no pod changed. Cancel is refused while a hook is `started`. | `recoverInterrupted` is covered without a hook. **Missing:** with a hook in `started`. |
| The target lease expires during the hook | **Gap.** The lease TTL is 2 minutes, and a hook may run up to 30. Nothing renews the lease during the hook, and `deployOnce` follows without checking it. A second process could take the target, and its tick could mark the deployment failed while the hook still runs. | **Missing.** |

The engine therefore changes in two ways. It renews the target lease at the
hook's start, renews it during the hook at half the TTL, and renews it again
after the hook. If a renewal fails, it stops before `deployOnce` with
`ErrTargetBusy`, the same as after the canary checks (#413). The four missing
tests come first.

A rerun of a hook after an interruption belongs to a new deployment, with a
new operation key (`ROLLOPS_DATABASE_OPERATION_ID`). A registered command that
starts external work should name that work after the key, or wait for it. The
documentation says so.

### 7. Upgrade order

rollopsd decodes declarations strictly, so the daemon must run this version
before any declaration uses `database`, as with ADR-0010.

## Scope

In scope:

- the declaration field;
- admission's registry check;
- registration;
- the requirement and the plan's drop line;
- image automation;
- the lease renewal and the four tests;
- the docs.

Not in scope:

- a list of hooks;
- typed hook kinds run by a target, such as "Job from CronJob", which would be
  a new capability;
- multi-image releases (#371, decided against).

## Consequences

- A service with a backup or a one-time migration can use declared releases
  and image automation, and the commands stay under operator review.
- An operator who requires a hook makes a declaration without it fail loudly
  instead of deploying without a backup.
- A release that asserts backward compatibility gets no automated proposals.
- A long hook keeps its target. Losing the lease stops the deployment instead
  of letting two writers race.

## Alternatives rejected

- **Hooks beside `workload`, per environment.** The domain, the fingerprint and
  the rollback rule already tie hooks to the release. A second place would be a
  parallel model.
- **A backup as an init container.** It runs per pod and on every restart.
- **Automation writes `backwardCompatible: false`.** As §5 shows, the plan would
  refuse every deployment of a service with automatic rollback and no reverse
  hook.
- **The requirement in Git.** The same edit that drops the hook could drop the
  requirement.

## Owner decisions

Decided by the owner on 2026-12-27.

1. **Compatibility under image automation.** When the current release asserts
   `backwardCompatible: true`, automation could copy it forward unread, or
   propose nothing and wait for a person. **Decided: automation proposes
   nothing; only `false` is copied forward.**
2. **One hook or a list.** A release names one forward and at most one reverse
   hook, as the catalog does today, or a list of them. **Decided: one forward
   hook and at most one reverse hook.** A list can come later without
   breaking anything.
