# ADR-0010 — Git declares the release; verification, not a person, admits it

- **Status:** accepted (2026-12-08, owner; merged in #346)
- **Date:** 2026-12-08
- **Spec:** `docs/architecture/rollops-next.md` §4.5, §8, §12, §24 · ADR-0004, ADR-0007, ADR-0008
- **Invariants touched:** INV-002, INV-003, INV-004, INV-005, INV-009, INV-012, INV-015
- **Decides:** how a release reaches the catalog under GitOps, and what admits it

## Context

Before the v1 cutover on 2026-12-06, rollopsd watched a v0 config with an
`imagePolicy`. When a new signed `v*` image appeared, rollopsd opened the pull
request that bumped the image (nox-intelligence #189), and merging it deployed.
Nobody touched the catalog.

Under v1, `.rollops/v1/<name>.json` is a `DesiredRelease` that holds only a
`releaseId`. Image automation proposes a new `releaseId` only after someone has
run `rollops artifact register` and `rollops release create`, both of which
require the unscoped `catalog.manage` permission. Without that admin step, the
watch reports `awaiting-release`. Nothing has deployed through v1 since the
cutover. nox-intelligence v0.31.0, vorhut v2.2.69 and a klarlabs.de release are
all blocked on that step.

That breaks OpenGitOps principle 2. What production should run is held in the
catalog database, and Git only points at it. It also contradicts this
repository's own rule that the Store is not desired-state truth: if the
database is lost, Git can no longer say what should be deployed.

These facts about production on 2026-12-08 shaped the decision:

| Observation | Consequence |
| --- | --- |
| rollopsd v1.0.0 decodes `DesiredRelease` with `DisallowUnknownFields` | A declaration carrying a new field is rejected by the running daemon, so the new daemon must run before any declaration changes. |
| The in-cluster rollopsd sets none of `ROLLOPS_COSIGN_KEY`, `ROLLOPS_PROVENANCE_BUILDERS`, `ROLLOPS_CATALOG_IMAGE_REGISTRIES` | The deploy-time artifact gate is off in production, and v1 image automation has no registry in scope. The `rollopsd-cosign` ConfigMap (kiln's public key) exists but is not mounted. |
| The rollopsd image does not contain `cosign` | `CosignVerifier` and `ProvenanceVerifier` run `cosign` as a subprocess, so they cannot pass in-cluster today. |
| `noxintel:v0.30.0` verifies against the kiln key. Its SLSA provenance names builder `https://github.com/klarlabs-studio/kiln@0.10.0`, source `git+https://github.com/Nox-HQ/nox-intelligence@refs/tags/v0.30.0` and `gitCommit` 4d11c68. | The trust chain this ADR relies on already exists for kiln-built images. |
| `noxintel:v0.31.0` (`sha256:bebc4e95255d13faa4e034c7b845fd7cb5694c4253720a761aeeba3dcd5c3d6b`) verifies against the same key. Its provenance names the same builder, source `refs/tags/v0.31.0` and `gitCommit` b34b57205ffdc577f1bf8e47ff99bbf77764d28c, the tagged commit. | The first release through this path satisfies every admission check, including the commit join. |
| `ghcr.io/klarlabs-studio/rollopsd` has no signature and no attestation for any digest | Admission would refuse a self-declaration for rollopsd (see Bootstrap). |
| The `rollops` self-watch runs in `detect` mode and holds only `rollouts.status` | rollopsd has never deployed itself. It has always been rolled out by applying a manifest. |

## Owner constraint (2026-12-08)

**The RollOps admin token is for break-glass use only.** No normal release step
may need it: not registration, not promotion, not image automation. Any
unavoidable admin step must be named here as the single documented break-glass
use, with the reason. This decision does not need one (see Bootstrap).

## Decision

### 1. Git declares the release content

A `DesiredRelease` may carry the release itself instead of, or alongside, a
`releaseId`:

```json
{
  "apiVersion": "rollops.klarlabs.de/v1",
  "kind": "DesiredRelease",
  "release": {
    "version": "0.31.0",
    "source": {
      "provider": "git",
      "repository": "https://github.com/Nox-HQ/nox-intelligence",
      "revision": "b34b57205ffdc577f1bf8e47ff99bbf77764d28c"
    },
    "artifacts": [
      { "role": "app", "kind": "oci-image",
        "locator": "ghcr.io/klarlabs-studio/noxintel@sha256:…" }
    ]
  },
  "strategy": "rolling"
}
```

The block follows the shape of ADR-0007's `rollops.release/v1` document, minus
the ID that the catalog assigns.

- **The digest is the locator's pin.** There is no separate `digest` field, so
  the two can never disagree. A locator that is not pinned with
  `@sha256:<64 hex>` is invalid (INV-003).
- **The source provider is `git` and the revision is a full commit SHA.** This
  is how migrated releases are recorded, and `SourceRevision.Validate` already
  enforces a full object ID for `git`. A tag or short SHA can be moved or can
  become ambiguous, and admission compares the revision literally.
- **Only `oci-image` artifacts are accepted for now.** Admission (§3) is defined
  for OCI signatures and attestations. Other kinds keep the `releaseId` path
  until their verification is defined. Database hooks are also not declarable
  for now: they are reviewed commands, and adding them belongs in a later ADR.
- **`releaseId` alone works exactly as before.** If a file carries both a
  `releaseId` and a `release`, they must resolve to the same catalog release,
  or the watch reports an error. Git cannot be allowed to say two things.

### 2. rollopsd derives the catalog records from Git, idempotently

On every tick in `detect`, `alert` or `reconcile` mode, the watch resolves the
declaration through these steps:

1. Resolve the project from the watch's catalog environment and the target from
   its single binding. This uses the same resolution as `releaseConfig`.
2. Look up each artifact by `(project, kind, digest)`. If every artifact exists,
   build the candidate release and look it up with `FindByFingerprint`.
   `Release.Fingerprint()` already covers the project, version, source and the
   role-to-artifact set. **The same content therefore resolves to the same
   release**, however often and from whichever commit it is declared.
3. If the release exists, use it. Verification is not repeated. The admission
   record (§3) was written when the release was created.
4. Otherwise, authorize, then admit (§3), then register the artifacts and the
   release in **one transaction**. Registration emits the existing
   `ArtifactRegistered` and `ReleaseCreated` events with the principal
   `system:gitops:<watch>` (INV-005). No new event types are added, so a
   v1.0.0 daemon can still read the log after a rollback.
5. Continue down the existing path with the resolved `releaseId`. Drift
   observation, planning, apply, verification and promotion are unchanged.

The release records where it came from, using annotations, which are outside
the fingerprint and already persisted:

| Annotation | Value |
| --- | --- |
| `rollops.klarlabs.de/declared-in` | `<repo URL>#<path>` |
| `rollops.klarlabs.de/declared-at` | the Git commit of the checkout that registered it |
| `rollops.klarlabs.de/admitted-by` | the verifier's verdict, e.g. `built by …/kiln@0.10.0 from b34b572` |

Declaring the same content again from a later commit reuses the release and
does not rewrite the annotations. The first declaration is the record.

**Registration happens in `detect` mode too.** INV-001 forbids planning from
mutating *targets*. Registering an immutable catalog record is not a target
mutation. The catalog is a projection of Git, and without that projection
`detect` cannot observe anything. `off` registers nothing.

**Authorization.** A new permission, `catalog.declare`, is checked through the
one policy engine (INV-004). The check is scoped to the resolved target
`{env, targetRef}`, the same scope as `rollouts.status` and `rollouts.plan`.
The catalog API keeps checking the unscoped `catalog.manage`, so a
target-scoped `catalog.declare` grant cannot register anything through
CLI/HTTP/gRPC/MCP, and it cannot register for another target. The admin role
gains `catalog.declare`.

### 3. Admission is by verification

Before registering anything, rollopsd verifies the declared artifact by its
pinned locator. **Every** one of these checks must pass:

1. **Signature.** `cosign verify` against `ROLLOPS_COSIGN_KEY`, or the keyless
   identity and issuer.
2. **Provenance.** A SLSA statement authenticated by the same key or identity,
   whose `runDetails.builder.id` matches `ROLLOPS_PROVENANCE_BUILDERS`. These
   are the existing `CosignVerifier` and `ProvenanceVerifier` rules.
3. **Join to the declaration.** The provenance `gitCommit` must equal the
   declared `source.revision`. If the provenance names a `git+<url>` source,
   its repository must equal the declared `source.repository`. Without this
   join, anyone able to write the declaration could attach a correctly signed
   image to an unrelated commit, and the catalog would record a false
   provenance claim.
4. **Source gate.** If `ROLLOPS_SOURCE_GATES` and `ROLLOPS_SOURCE_KEYS` are
   configured, the existing `SourceGateVerifier` must also pass, joined to the
   same commit.

Admission also runs for every artifact in the release, not only the `app` role.

**Refusal.** A declaration that fails admission is never registered. The watch
reports `declaration refused: <detail>` in the log and the repo outcome. It
retries on every reconcile tick, because a builder can attach its attestation
shortly after pushing the image, and caching a refusal would wedge that case.
Repeated identical refusals are logged once, through the watch's existing
failure streak. Nothing on the target changes.

**Fail-closed when admission is not configured.** If no cosign key or keyless
identity is set, or `ROLLOPS_PROVENANCE_BUILDERS` is empty, a declaration with
a `release` block is refused with `declaration refused: admission is not
configured (set ROLLOPS_COSIGN_KEY and ROLLOPS_PROVENANCE_BUILDERS)`. There is
no opt-out flag. A deployment without signing can keep using `releaseId`, which
leaves registration as an explicit catalog action. A signature without
provenance is not enough: a stolen key could sign an arbitrary image
(`docs/image-automation.md`).

Admission adds to the deploy-time artifact gate and does not replace it. The
gate still verifies the image again at apply time when it is configured.

`cosign` becomes part of the rollopsd image, pinned by version and sha256 in
the same way as `kubectl`. Shelling out to `cosign` stays consistent with the
existing verifiers. See the alternatives for why the Go sigstore libraries are
not used instead.

### 4. Image automation proposes a declaration, and the merge is the gate

When the registry offers a newer candidate under the watch's `imagePolicy`, the
watch follows these steps:

1. If a matching catalog release already exists, the behaviour is unchanged:
   the watch proposes its `releaseId`.
2. Otherwise, rollopsd admits the candidate `repo@digest` against its own
   provenance. The source is the current release's provider and repository,
   with the revision taken from the provenance `gitCommit`, and the join in
   §3.3 still applies.
3. If admission passes, rollopsd writes a declaration with the new `release`
   block, and no `releaseId`, through the existing writeback. The default is a
   pull request on `rollops/release/<hash>`. **Nothing is registered at proposal
   time.** Registration happens when the merged declaration is reconciled, so a
   person merging in Git is the gate, and an unmerged proposal leaves no trace
   in the catalog.
4. A candidate that fails admission reports the new outcome `refused`, and no
   pull request is opened.
5. `awaiting-release` remains only for a watch where admission is not
   configured.

The writeback uses the watch's existing Git credential, which is the in-cluster
GitHub App. No new long-lived token is introduced.

## Bootstrap and rollback

### Why the first rollopsd cannot derive its own release

1. The daemon that would read a self-declaration is v1.0.0, which rejects the
   `release` field.
2. The self-watch is `detect`-only. Letting rollopsd reconcile its own
   Deployment means a daemon replacing itself in the middle of a rollout, which
   loses its own verify-and-promote step. That needs its own design and is out
   of scope here.
3. rollopsd images carry no signature or provenance, so admission would refuse
   the declaration even if steps 1 and 2 were solved.

### The bootstrap path: the reviewed manifest, with no RollOps admin token

This is the same path every rollopsd upgrade has used so far.

1. Merge the implementation and tag a rollopsd release. CI builds the image.
2. In a reviewed PR to this repository, update
   `deploy/kubernetes/rollopsd-deployment.yaml` with these changes:
   - pin the new image by digest;
   - mount the `rollopsd-cosign` ConfigMap and set
     `ROLLOPS_COSIGN_KEY=/etc/rollops/cosign/cosign.pub`;
   - set `ROLLOPS_PROVENANCE_BUILDERS=https://github.com/klarlabs-studio/kiln@`;
   - set `ROLLOPS_CATALOG_IMAGE_REGISTRIES=ghcr.io`;
   - set `ROLLOPS_ARTIFACT_GATE=off`. Without it, the same settings would turn
     on the existing deploy-time gate for every image that every watch
     deploys. On 2026-12-08 the managed workloads included `postgres`,
     `redis`, `apache/age`, `timescale/timescaledb` and `chainguard/minio`,
     which no configured builder signs. Their next deploy would be refused.
     Admission still applies to every declared release. Turning the
     fleet-wide gate on needs a per-image trust policy first (ADR-0011).
3. An operator applies that manifest with **cluster** credentials, which is
   the platform's own break-glass path. No RollOps admin token is involved,
   and the change was reviewed in Git before anyone applied it. Wait for the
   rollout and for the startup lines `artifact gate: off …` and `declared
   releases admitted by signature + provenance from …`.
4. Then grant `catalog.declare` to each watch's role, scoped to its target, in
   the watch policy ConfigMap (`rollopsd-watch-v1-fleet`, `policy.yaml`). For
   nox-intelligence that is `{perm: catalog.declare, env: prod, targetRef:
   nox-intel/prod/noxintel}` in `noxintel-v1-gitops`. The order matters:
   v1.0.0 rejects a policy file that names an unknown permission.
5. Only after the new daemon is running and reports `declared releases
   admitted by signature + provenance from …`, convert application declarations to the
   inline form in application-repository PRs, or let image automation do it.

**No RollOps admin-token step remains.** The operator actions are steps 3 and
4: Kubernetes applies of reviewed configuration.

**What stays in the catalog for rollopsd itself:** `.rollops/v1/rollopsd.json`
keeps its `releaseId` until rollopsd images are built by an allowed builder
(kiln, or a signing and attesting step in `release.yml`). That is a follow-up.
Once it lands, `rollopsd.json` can carry the inline declaration. The detect
watch then derives the release from Git, and the running rollopsd is recorded
in Git. Upgrades still go through the reviewed manifest.

### Rollback

- **Daemon.** Re-apply the previous manifest, which pins v1.0.0 at
  `sha256:88fb1a73ea366f70a635f14eaa1cc8577584dd4040fb21e9fff2d03ce3582373`.
  No schema migration is involved: annotations already exist (migration 0013),
  and no new event types are written. The `catalog.declare` grant is ignored
  by v1.0.0, but its policy-file validation rejects unknown permissions, so
  remove the grant **before** rolling back.
- **Declarations.** After a rollback, v1.0.0 reports `invalid DesiredRelease
  JSON` for any watch whose file already uses the inline form. Nothing on the
  target changes, but the watch stops observing. To restore observation,
  replace the `release` block with the `releaseId` that the new daemon
  registered. That ID appears in the watch log and in `rollops release list`
  under the `declared-in` annotation.
- **A bad release.** This is a Git revert of the declaration. The previous
  content resolves by fingerprint to the release that already exists, and the
  normal reconcile path deploys it.

## Amendment: vendor-neutral admission (2026-12-08, owner)

RollOps must not depend on any particular CI, builder or source verifier. It
must work with any of them, as Flux and Kargo do.

- **Standard artifacts only.** Admission verifies cosign signatures, keyed or
  keyless (with a configurable signer identity and OIDC issuer), and SLSA v1
  provenance in in-toto attestations. A builder is trusted only because its
  builder ID is configured.
- **No vendor code paths.** Admission has no kiln- or warden-specific code
  paths and no hard-coded identities, and it ignores builder-private
  extensions. kiln is one configured builder ID in this deployment. The
  source gate is an optional SLSA verification summary, never required.
- **Interoperability proofs come later, as ADR-0011 work:**
  - a second independent producer;
  - Notation signatures;
  - standard signed commits and tags;
  - documentation that uses no klarlabs tools;
  - an import test.

## What keeps working

This ADR changes how a release enters the catalog. It changes nothing
downstream of that.

- **The catalog model.** A release is still one source commit plus
  digest-pinned artifacts by role, and it is still immutable after creation
  (INV-002, INV-003). RollOps stores references, never bytes (ADR-0004). A
  declared release is the same `Release` row as an API-registered one, with the
  same fingerprint, so the two paths converge on one record.
- **The delivery path after admission.** Deployment plans, approvals bound
  to the plan hash, verification before promotion, and reviewed rollback to a
  promoted baseline run unchanged. A declared release goes through the same
  `ReconcileDesiredRelease` path as one named by `releaseId`.
- **Target SDK v1 and `rollops.release/v1`.** Targets and `target/1` plugins
  see no new field. The desired state of a deployment is still the release
  (ADR-0007). The inline block is how Git names that release, not a second
  desired-state format.
- **Every transport and the stores.** CLI, HTTP, gRPC, MCP and the dashboard
  read and act on the same catalog. RBAC and OIDC map callers into one policy
  engine (INV-004). SQLite stays the only store. No migration is added,
  because the provenance annotations reuse the annotation column from
  migration 0013.
- **The admin API, as documented break-glass.** `catalog.manage` and the
  static admin token keep working exactly as `docs/authentication.md` and
  `docs/oidc-auth.md` describe. They are just no longer needed for any normal
  release step.
- **Existing `DesiredRelease` files.** A file with only a `releaseId` parses,
  resolves and deploys exactly as before. Converting a watch to the inline
  form is opt-in, per watch.

## Compared with alternatives

Each competitor claim below was checked against the project's official
documentation on 2026-12-08 ([sources](#sources)). Where a claim is that a
feature is *absent*, the vendor docs do not say so; it means the feature does
not appear in their documentation. Those claims are marked *(not documented)*.

| Tool | Model | Closest to this ADR | Differs |
| --- | --- | --- | --- |
| Argo CD | Git is the source of truth for desired state, reconciled into Kubernetes [1]. | Desired state in Git, applied by a controller. | Kubernetes only [1]. No release object that bundles a version, a source commit and artifacts *(not documented)*. Kargo's docs describe GitOps as giving "no specific guidance" on promotion between stages [4]. Source integrity covers Git commits by GnuPG only, and that GPG page is marked deprecated [2][3]. No image signature verification in its docs *(not documented)*. Argo CD Image Updater writes image changes back to Git, with no signature check in its docs [5]. |
| Flux | Keeps Kubernetes clusters in sync with Git, OCI, Helm and bucket sources [6]. | `OCIRepository.spec.verify` checks cosign or Notation signatures, and keyless identity is matched by OIDC issuer and subject [7]. Image automation commits to Git and can push to a separate branch [8]. | Kubernetes only [6]. The verification is signer identity, not SLSA provenance or a builder allowlist *(not documented)*. Flux pushes the branch but does not open the PR itself [8]. Promotion is a do-it-yourself GitHub Actions workflow [9]. |
| Argo Rollouts / Flagger | Progressive delivery on Kubernetes: canary and blue-green with weighted traffic through Traefik (`TraefikService`), Gateway API and meshes [10][11][13][14][15]. | Metric analysis (Prometheus and others) gates each step. A failed analysis aborts and rolls back [12][16]. | Not a release catalog or a GitOps source. They act on a workload that something else deploys. Neither verifies image signatures *(not documented)*. |
| Kargo | Freight is a "meta-artifact" referencing image, chart and commit revisions, promoted through Stages [4]. Promotion steps commit, push and open pull requests [18]. | The closest model to this ADR: a typed bundle of artifact references, promoted through environments by Git changes, with verification gating each Stage through Argo Rollouts `AnalysisTemplate`s [17]. | Requires Kubernetes and delegates the deploy to Argo CD [4]. Its "Verifying Images" page covers only Kargo's own images, so there is no signature or provenance check on Freight *(not documented)*. |
| Octopus Deploy / Harness CD | Octopus: a release is a snapshot of the process, package versions and variables, promoted through Lifecycle phases [19][20]. Harness: pipelines deploy to many platforms, with Continuous Verification that can roll back [23][24]. | A first-class release promoted through environments, and non-Kubernetes targets (VMs, SSH, WinRM, serverless) [21][23]. This is the shape of the v1 catalog today. | Releases are created in the product, not declared in Git *(unverified: neither vendor's docs say where the release record is stored)*. Octopus Config as Code puts the *process* and non-sensitive variables in Git [22]. Harness GitOps is built on Argo CD as its only reconciler [25]. |

**Where RollOps leads, once this ADR lands:**
- **A verified supply chain from commit to production.** Any CI signs the
  image and attests SLSA provenance. RollOps admits only an image whose
  signature, trusted builder ID and source commit all agree with the commit the
  merge declared. An optional source verification summary can be added on top.
  No tool above checks builder provenance *and* joins it to the declared
  commit at the point where a release is created. In this deployment the
  builder is kiln and the summary comes from warden, but nothing in RollOps
  requires either.
- **Targets beyond Kubernetes.** SSH, FTP and Kubernetes run through one
  Target SDK v1, behind declared capabilities (ADR-0006). Octopus and Harness
  cover more platforms; among the Git-native tools, only RollOps does this.
- **An agent-first control plane.** MCP is a first-class transport with the
  same policy engine, and approvals bind to a plan hash, so an agent cannot
  apply something other than what was reviewed.
- **One binary and SQLite.** No Kubernetes is needed to run RollOps itself.

**Where RollOps trails:**
- **Traffic splitting.** Rollouts and Flagger split traffic across Traefik,
  Gateway API and meshes [10][14][15]. RollOps splits only through a reviewed
  Gateway API `HTTPRoute` (`docs/traffic-routing.md`). Its Kubernetes canary
  without that is a health-gated bake, which it reports honestly as "not a
  traffic split". The production cluster routes through Traefik with no
  `GatewayClass`, so in practice it has no split today.
- **Analysis cadence.** Rollouts and Flagger analyse at every step [12][16].
  RollOps analyses after the final canary bake, and an inconclusive result
  pauses rather than rolls back.
- **Maturity and ecosystem.** RollOps has no published conformance runner
  for out-of-process plugins, no end-to-end examples on a disposable cluster,
  and no interop guide for teams on Flux or Argo CD.

These gaps are follow-up work in ADR-0011. They are deliberately separate from
this change.

### Sources

1. Argo CD overview: <https://argo-cd.readthedocs.io/en/stable/>
2. Argo CD GPG verification, marked deprecated: <https://argo-cd.readthedocs.io/en/stable/user-guide/gpg-verification/>
3. Argo CD source integrity: <https://argo-cd.readthedocs.io/en/stable/user-guide/source-integrity/>
4. Kargo core concepts: <https://docs.kargo.io/user-guide/core-concepts/>
5. Argo CD Image Updater write-back: <https://argocd-image-updater.readthedocs.io/en/stable/basics/update-methods/>
6. Flux: <https://fluxcd.io/flux/>
7. Flux `OCIRepository` verification: <https://fluxcd.io/flux/components/source/ocirepositories/#verification>
8. Flux `ImageUpdateAutomation` push: <https://fluxcd.io/flux/components/image/imageupdateautomations/#push>
9. Flux promotion with GitHub Actions: <https://fluxcd.io/flux/use-cases/gh-actions-helm-promotion/>
10. Argo Rollouts with Traefik: <https://argo-rollouts.readthedocs.io/en/stable/features/traffic-management/traefik/>
11. Argo Rollouts traffic plugins (Gateway API): <https://argo-rollouts.readthedocs.io/en/stable/features/traffic-management/plugins/>
12. Argo Rollouts analysis: <https://argo-rollouts.readthedocs.io/en/stable/features/analysis/>
13. Flagger: <https://docs.flagger.app/>
14. Flagger with Traefik: <https://docs.flagger.app/tutorials/traefik-progressive-delivery>
15. Flagger with Gateway API: <https://docs.flagger.app/tutorials/gatewayapi-progressive-delivery>
16. Flagger deployment strategies: <https://docs.flagger.app/usage/deployment-strategies>
17. Kargo verification: <https://docs.kargo.io/user-guide/how-to-guides/verification>
18. Kargo `git-open-pr`: <https://docs.kargo.io/user-guide/reference-docs/promotion-steps/git-open-pr>
19. Octopus releases: <https://octopus.com/docs/releases>
20. Octopus lifecycles: <https://octopus.com/docs/releases/lifecycles>
21. Octopus deployment targets: <https://octopus.com/docs/infrastructure/deployment-targets>
22. Octopus Config as Code: <https://octopus.com/docs/projects/version-control>
23. Harness CD integrations: <https://developer.harness.io/docs/continuous-delivery/cd-integrations>
24. Harness Continuous Verification: <https://developer.harness.io/docs/continuous-delivery/verify/verify-deployments-with-the-verify-step>
25. Harness GitOps basics: <https://developer.harness.io/docs/continuous-delivery/gitops/get-started/harness-git-ops-basics>

## Consequences

- Desired state lives in Git, as a versioned record that cannot change after it
  is committed. If the catalog database is lost, the declared releases are
  re-registered from Git. Only history is lost, which is ADR-0004's promise
  extended to releases.
- The trust decision moves from a person running admin commands to policy:
  which keys and builders are trusted. The person's remaining role is the Git
  merge, which is reviewable and attributable.
- Every watch that wants inline declarations needs one scoped grant and a
  configured verifier. A misconfiguration is visible as `declaration refused`.
  It cannot silently deploy.
- Admission costs two `cosign` calls the first time a given content is seen,
  and nothing afterwards.
- The rollopsd image grows by the `cosign` binary: about 140 MiB uncompressed
  for v3.1.6 on linux/amd64. This is the price of keeping one verification
  path. If it becomes a problem, replacing it with sigstore-go is its own
  decision.
- The `DesiredRelease` schema gains a field. Old daemons reject it, which is
  why the bootstrap order above matters.

## Alternatives rejected

- **Deterministic release IDs derived from content.** This would make "same
  content, same ID" hold across databases. It conflicts with ADR-0001's
  time-ordered IDs, and `FindByFingerprint` already gives the same guarantee
  within the database, which is the only place IDs mean anything.
- **Admit at apply time only (register unverified, verify on deploy).** The
  catalog would accumulate records of unverified images, and the declaration
  would be accepted for releases nobody should trust. Admission is where
  Git's claim becomes a catalog fact, so verification belongs there.
- **Let image automation register on discovery.** That turns a registry push
  into a catalog write without a Git change, which is exactly the "state outside
  Git" problem this ADR exists to remove.
- **Reuse a target-scoped `catalog.manage`.** This would work today because the
  API checks it unscoped. It would quietly widen the moment any API path starts
  scoping that check. A distinct permission states the narrower right
  explicitly.
- **Native Go verification (sigstore-go).** It removes the subprocess, but it
  adds a large dependency tree for a check the existing verifiers already make
  through `cosign`. Two verification paths with different semantics would be
  worse than one. It can be revisited as its own decision.
- **An unverified mode for declarations.** This would reintroduce the
  admin-equivalent power (deploy anything) for anyone with write access to Git,
  without the review the admin path at least implies.
