# ADR-0012 — Git declares the workload a release deploys into

- **Status:** proposed
- **Date:** 2026-12-09
- **Spec:** `docs/architecture/rollops-next.md` §4.4, §8, §12 · ADR-0002, ADR-0007, ADR-0010
- **Invariants touched:** INV-003, INV-004, INV-005, INV-009, INV-012, INV-013, INV-015
- **Decides:** where the Kubernetes Deployment that an OCI image release lands in comes from, how it reaches the environment binding, and which container the image replaces

## Context

ADR-0010 moved the *release* into Git. The *workload* an image release lands
in did not move. It is still the `manifest` literal in the environment's
target binding, written once through the catalog API.

That broke nox-intelligence v0.31.0 in production on 2026-12-09:

- The v1 cutover enrolled the running workloads through the API. Their
  Kubernetes bindings carry only `ref`, `namespace` and `resource`; the cutover
  releases deploy manifest bundles, which need nothing more. The cutover-era
  migration could not have produced an inline nox binding: it rejected every
  real Deployment, and its bundle path refuses nox's `spec.image` override
  (#362).
- ADR-0010 admitted nox's declared `oci-image` release. Planning it needs a
  reviewed Deployment to put the image in, and the binding has none. Every
  reconcile fails (`the binding has no inline "manifest"` since #362).
- Bindings have no update path. The only remedies were a hand-made
  environment or the admin token. Both are unreviewed catalog state, which is
  the problem ADR-0010 exists to remove.

The inline contract also requires exactly one container and no init
containers. Six vorhut services run a `busybox` init container, and
klarlabs-site runs a contact sidecar, so none of them can take an image
release either.

## Decision

### 1. The DesiredRelease names the workload, by path in the same commit

```json
{
  "apiVersion": "rollops.klarlabs.de/v1",
  "kind": "DesiredRelease",
  "release": { "…": "as in ADR-0010" },
  "workload": {
    "manifest": "deploy/kubernetes/noxintel-deployment.yaml",
    "container": "noxintel"
  },
  "strategy": "rolling"
}
```

- `manifest` is a path relative to the repository root. It is read from the
  same checkout and commit as the declaration, through `os.Root`, so it cannot
  leave the checkout. It must be a regular file of at most 256 KiB.
- The file may hold several documents, such as a break-glass file with a
  PodDisruptionBudget. rollopsd takes the **one** `apps/v1` Deployment whose
  `metadata.namespace` and name match the binding's `namespace` and
  `resource`. If none or several match, the declaration is refused. The other
  documents are not deployed by this path.
- `container` names the container the release image replaces.
- `workload` works with a declared `release` and with a `releaseId` alone. It
  does not change the target's identity: `ref`, `namespace`, `resource` and
  `cluster` stay as bound.

A path rather than inline YAML keeps one reviewed file per workload. That file
is also what an operator applies by hand when rollopsd is down.

### 2. Admission is the Git merge and the same `catalog.declare` grant

The workload is reviewed by the merge that puts it in the watched branch,
exactly like the declaration. There is no signature to verify, because there
is no build. Applying it to the binding is checked with `catalog.declare` on
the resolved `{env, targetRef}` scope, the grant that already admits the
release (ADR-0010 §2, INV-004). It runs as `system:gitops:<watch>` (INV-005).
No new permission or token is introduced, and the admin token stays
break-glass.

### 3. rollopsd projects the workload onto the binding, idempotently

On every tick in `detect`, `alert` and `reconcile` mode, before the release is
resolved:

1. Read and select the Deployment (§1), then validate it (§4).
2. Normalise it: decode it, drop comments and anchors, and encode it again.
   That stores no review comments, and the same document gives the same
   bytes.
3. If the binding already holds those bytes and that container, do nothing.
   Declaring the same workload again never writes, so the step is idempotent
   (INV-015).
4. Otherwise, in one transaction, update the binding's `manifest` and
   `container`, and set its labels `rollops.klarlabs.de/declared-in`
   (`<repo>#<path>`) and `rollops.klarlabs.de/declared-at` (the commit).
   Append `environment.binding.declared` (INV-013). An unknown event type read
   back is not an error, so a rollback can still read the log.

Like registering a release, this projects Git into the catalog and does not
mutate a target (INV-001). `off` does nothing. Updating the binding changes
what the *next* image plan renders. It never re-plans or re-applies the
deployed release (INV-011).

### 4. A named container replaces exactly one image

With `container` set, the inline contract becomes:

- one `apps/v1` Deployment matching the binding, as before;
- the named container is in `spec.template.spec.containers`, exactly once.
  Init and sidecar containers pass through unchanged;
- every container and init container on the named container's image
  repository takes the release image too (amended 2026-12-10, below);
- every other container and init container is pinned by
  `@sha256:<64 hex>` (INV-003);
- the credential rules apply to every container's and init container's
  literal environment, and to labels and annotations (INV-012);
- no ephemeral containers.

The Kubernetes target replaces the image of the container with that name and
of every container and init container on its repository. Without `container`,
the existing rule (exactly one container, no init containers) and the existing
image match stay unchanged.

### 5. Manifest bundles ignore an inline workload

The release decides what deploys (ADR-0007). A bundle release plans from its
bundle, so the bundle path skips a binding's `manifest` and `container`.
That lets an app declare its workload while it is still on its cutover bundle
release, ahead of its first image release.

### Amendment (2026-12-10): the release repository moves together

As first accepted, §4 moved the named container only. kraftsport-coach's api
runs its migrations in a `migrate` init container built from the api image
itself, pinned in Git to the running release. Under the first rule, image
automation would move the app to each new release while `migrate` stayed on the
old digest: the new release's migrations would never run before its code
starts. pet-medical-server has the same need with a separate migrate image,
which this amendment does not cover.

So the repository of the named container, as written in Git, is the release
repository. Every container and init container whose image is on that
repository (registry and path, ignoring tag and digest) takes the release
image. Because Git's tag or digest for them is never deployed, they need not
be pinned. Images on any other repository are unchanged and still must be
pinned.

This is not the heuristic rejected below. The anchor is the container the
declaration names, not a guess from the release image, and nothing falls back
to replacing every image. A busybox init container or a sidecar from another
repository never moves, so vorhut's workloads render exactly as before.

## Rollout and rollback

- **Order.** Daemons up to v1.1.2 decode `DesiredRelease` with
  `DisallowUnknownFields` and refuse `workload`. rollopsd must run this release
  before any app repo declares a workload.
- **Rollback.** An older daemon refuses a binding with `container` in the
  image path and a binding with `manifest` in the bundle path. Both fail
  closed: apps that declared a workload stop planning, and the workloads keep
  running what they run. Rolling forward again resumes them. Making an older
  daemon plan those apps would mean restoring their bindings, which only the
  break-glass path can do. So the normal rollback is to roll forward, or to
  revert the app's declaration and accept that it stays put.

## Consequences

- A Git merge alone moves an OCI image release onto any enrolled Kubernetes
  workload. Nothing in the catalog is hand-edited.
- If the catalog database is lost, Git now holds both what runs and where it
  runs.
- Sidecars and init containers no longer force a manifest bundle. They must be
  digest-pinned, which the bundle path already required.
- `DesiredRelease` gains one optional field. The target spec gains
  `container`.

## Alternatives rejected

- **Hand-made or admin-made environment.** This is unreviewed catalog state,
  the failure that caused this ADR.
- **Ship nox as a manifest bundle.** It would give up image releases and
  ADR-0010 admission by signature and provenance.
- **Carry the manifest inline in the JSON.** Multi-line YAML in a JSON string
  is unreviewable, and it would duplicate the break-glass file.
- **Read the live Deployment as the base.** Planning would depend on cluster
  state, not on Git.
- **Replace every container whose repository matches.** This is today's
  heuristic. With sidecars it is ambiguous, and its fallback replaces every
  image. (The amendment matches on the *named* container's repository and has
  no fallback.)
