# Image automation

## v1 DesiredRelease watches

A `DesiredRelease` declares what an environment should run. It can name a
catalog release by `releaseId`, or it can carry the release content itself, so
that Git, not the catalog database, holds the desired state
([ADR-0010](adr/0010-git-declares-the-release-and-verification-admits-it.md)):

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
  "strategy": "rolling",
  "imagePolicy": {
    "mode": "patch",
    "pattern": "^v",
    "allowedRegistries": ["ghcr.io"],
    "writeback": "pull-request"
  }
}
```

rollopsd registers the artifact and release from the declaration, in every
mode except `off`. Registration happens once: the same content always resolves
to the same catalog release, and the release records the repository, path and
commit it was declared in. A declaration is registered only when **admission**
verifies every artifact:

- the image signature verifies against `ROLLOPS_COSIGN_KEY` or the keyless
  identity;
- its SLSA provenance comes from a builder in `ROLLOPS_PROVENANCE_BUILDERS`;
- the provenance commit is the declared `source.revision`, and its repository is
  the declared `source.repository`;
- the source gate passes, if `ROLLOPS_SOURCE_GATES` and `ROLLOPS_SOURCE_KEYS`
  are set.

Admission uses only standard artifacts: cosign signatures and SLSA v1
provenance in in-toto attestations. It works with any CI and any signer. A
builder is trusted only because its builder ID is listed. A builder's private
extensions never affect admission, so `ROLLOPS_PROVENANCE_REQUIRE_REPROVED`
applies only at deploy time. For example, with a key held by your CI:

```bash
ROLLOPS_COSIGN_KEY=/etc/rollops/cosign/cosign.pub
ROLLOPS_PROVENANCE_BUILDERS=https://ci.example.com/builders/release@
```

A repository whose images are signed with its own key, not the fleet key, can
be trusted for that watch only. Set `admissionKeyFile` on the watch entry to a
mounted public key
([ADR-0013](adr/0013-a-watch-can-trust-its-own-signing-key.md)):

```json
{ "name": "kraftsport-coach", "admissionKeyFile": "/etc/rollops/watch-keys/kraftsport-coach.pub", "…": "…" }
```

That watch's declarations, and image automation's candidates for them, are then
verified with that key alone. The fleet key and the keyless identity are not
consulted for it. The builder policy, the commit and repository join, and the
source gate still apply. Every other watch keeps the fleet admission. The file
must hold exactly one PEM public key and no private key; the daemon refuses to
load the watch configuration otherwise. A declaration cannot name a key. The
deploy-time gate below still uses the fleet authority, so such a watch needs
`ROLLOPS_ARTIFACT_GATE=off`.

Keyless verification uses `ROLLOPS_COSIGN_IDENTITY` and
`ROLLOPS_COSIGN_ISSUER`. That identity must have signed both the image and its
provenance. A pipeline whose provenance is signed by a different identity, such
as a reusable generator workflow, is not yet supported (ADR-0011).

The same settings also enforce the deploy-time gate below on every image that
every watch deploys, including third-party images that no configured builder
signs. To use admission before every image in the fleet is signed, set
`ROLLOPS_ARTIFACT_GATE=off`. Declared releases are still admitted only by
verification.

A private image needs registry credentials for cosign as well. rollopsd
gives it `ROLLOPS_REGISTRY_USER` and `ROLLOPS_REGISTRY_TOKEN` for
`ROLLOPS_REGISTRY_CREDENTIAL_HOST` only, the scope the image scanner uses, and
only if that host is in `ROLLOPS_CATALOG_IMAGE_REGISTRIES` when the list is
set. At startup it writes them to a Docker `config.json` (mode 0600, in a 0700
directory under the temp directory) and runs cosign with `DOCKER_CONFIG`
pointing at it. The credentials never appear on cosign's command line or in the
log, and cosign does not inherit the daemon's `ROLLOPS_*` settings. Without a
credential host, a private image is refused with `UNAUTHORIZED`.

cosign caches Sigstore's trust root under `~/.sigstore`. With a read-only root
filesystem, mount a writable volume there, as the reference manifest does.

Admission is fail-closed. Without a key or identity and a builder policy, a
declared release is refused with `declaration refused: admission is not
configured`. A refused declaration is never registered and never deployed.
The watch identity needs `catalog.declare` for its target:

```yaml
- {perm: catalog.declare, env: prod, targetRef: nox-intel/prod/noxintel}
```

This grant is scoped to one target, and it does not satisfy the unscoped
`catalog.manage` that the catalog API requires.

### Declare the workload

An image release replaces one container's image in the Deployment its
environment binding carries. Name that Deployment in the declaration, by its
path in the same repository, and name the container the release image replaces
([ADR-0012](adr/0012-git-declares-the-workload-a-release-deploys-into.md)):

```json
{
  "apiVersion": "rollops.klarlabs.de/v1",
  "kind": "DesiredRelease",
  "release": { "…": "…" },
  "workload": {
    "manifest": "deploy/kubernetes/noxintel-deployment.yaml",
    "container": "noxintel"
  }
}
```

- The file is read from the same commit as the declaration, and the path cannot
  leave the checkout. It is a regular `.yaml` or `.yml` file of at most 256 KiB.
- From the file, rollopsd takes the one `apps/v1` Deployment whose namespace and
  name match the binding's `namespace` and `resource`. Other documents, such as
  a PodDisruptionBudget kept with a break-glass copy, are not deployed by this
  path.
- The named container takes the release image. So does every other container
  and init container whose image is on the named container's repository, such
  as a `migrate` init container that runs the app's own image: it always runs
  the release it migrates for. Init containers and sidecars on other
  repositories are applied as written and must be pinned by `@sha256:` digest.
  The credential rules of the inline contract apply to every container.
- The same `catalog.declare` grant admits the workload. rollopsd stores it,
  without comments, as the binding's `manifest` and `container`, and labels the
  binding with `rollops.klarlabs.de/declared-in` and
  `rollops.klarlabs.de/declared-at` (the commit). It appends
  `environment.binding.declared`. Declaring the same Deployment again writes
  nothing.
- A release that deploys a manifest bundle ignores the declared workload, so
  the workload can be declared before the first image release.

rollopsd v1.1.2 and earlier reject a declaration with `workload`. Upgrade the
daemon before adding it.

When the registry offers a newer image, image automation proposes the change
in Git:

- If the catalog already holds a matching release, a file that uses
  `releaseId` gets the new ID. The commit or pull request title calls out
  changes to its reviewed database hooks. A file that declares content gets
  the new content when its hooks match.
- Otherwise, rollopsd verifies the candidate image and reads the source commit
  from its provenance. It then writes a digest-pinned `release` declaration.
  Nothing is registered until the change reaches the tracked branch: merging
  the pull request is the gate.
- A candidate that fails verification reports `refused`, and no change is
  proposed.
- A watch without admission reports `awaiting-release` when a version is
  available but no matching catalog release exists.

The candidate must use the same OCI repository as the current release. Its
provenance must name the current release's source repository.

An inline proposal keeps the current release's [reviewed database hooks](api-v1.md#reviewed-database-hooks).
The watch reports `awaiting` and names the version when a registered candidate
has different hooks from the inline declaration, the target's hook
requirements are unmet, or a new declaration would reuse a registered version.
When the current release says `backwardCompatible: true`, a person needs to
review and declare compatibility for the next image, and the watch reports
`awaiting`.

- Run the watch in `reconcile` mode with `ROLLOPS_IMAGE_AUTOMATION` enabled.
  Set `ROLLOPS_CATALOG_IMAGE_REGISTRIES` to a comma-separated list of trusted
  registry hosts. The optional `allowedRegistries` in Git can narrow that list.
- Private registry credentials from `ROLLOPS_REGISTRY_USER` and
  `ROLLOPS_REGISTRY_TOKEN` require a matching
  `ROLLOPS_REGISTRY_CREDENTIAL_HOST`. v1 registry reads use HTTPS and stay
  within the configured registry's authentication domain.
- `patch`, `minor`, `major`, and `any` select a higher stable semantic version
  relative to the current catalog release version. A leading `v` is optional.
  `digest` follows an explicit `tag`. It matches the digest to an unambiguous
  registered release. For a digest without a matching release, the watch
  waits for a release with its own version.
- `pull-request` is the default. Set `writeback` to `push` for a branch Rollops
  can push directly. When commit signatures are required, direct writeback
  must produce a signature the watcher trusts. Rollops reconciles the new
  release only after a fresh pull of the tracked branch.
- `merge` decides who merges a pull request proposal, and so who approves the
  deploy. With `auto`, the default, Rollops turns on GitHub auto-merge when the
  repository allows it. The proposal then merges and deploys as soon as its
  required checks pass. With `manual`, Rollops never turns auto-merge on, and
  it turns it off on a proposal that was opened under `auto`. A person merging
  the proposal is then the deploy approval. If Rollops cannot turn auto-merge
  off, the watch reports an error rather than leave the proposal armed.
  `merge` does not apply when `writeback` is `push`.
- The watch identity needs scoped status, plan, apply, and promote permissions,
  plus rollback permission if the declaration requests automatic rollback.
  Rollops scans once the current desired release matches the target and its
  dependencies are promoted. A declaration using `activateAfterDeployment`
  needs a separate activation step before image automation can begin.

Migration preview carries equivalent pinned OCI policies for full or shallow
GitOps watches. It reports review when the existing tag is mutable, the
semantic version anchor is ambiguous, or the watch also has an activation
schedule.

## Artifact provenance at apply time

A signature and provenance answer different questions, and RollOps can now
require both — plus the source gate's own verdict.

`cosign verify` proves somebody holding the key vouched for these bytes. It
says nothing about where they came from — an attacker who obtains the signing
key can sign an arbitrary image, and a signature-only gate deploys it.
Provenance pins the artifact to a source commit and to the platform that built
it, which the same stolen key no longer satisfies.

```bash
ROLLOPS_COSIGN_KEY=/etc/rollops/cosign.pub
ROLLOPS_PROVENANCE_BUILDERS=https://github.com/klarlabs-studio/kiln@
ROLLOPS_SOURCE_GATES=https://warden.klarlabs.de
ROLLOPS_SOURCE_KEYS=E/ke5rX9+WmV4nRgD87kAwwfKDAiCx3mnRMfjHxFq0k=   # warden key show
```

Three claims by three authorities, each checkable on its own:

| Claim | Who says it | Attestation |
|---|---|---|
| somebody vouched for these bytes | whoever holds the key | the signature |
| this artifact was built from commit C | the build platform | SLSA build provenance |
| commit C passed its policy | the source gate | SLSA verification summary |

The third is the source gate's own **signed** statement, carried onto the
artifact by the builder but not re-signed by it. RollOps verifies it against
the gate's own public key (`ROLLOPS_SOURCE_KEYS`), not against cosign's — so
the claim stands on the gate's signature and the builder is only a courier.
That is what lets an auditor follow the chain without trusting the pipeline
that produced it.

Each tool signs what it is entitled to assert and nothing else. No tool
vouches for another's verdict, and no verification step requires trusting a
tool other than the one that made the claim being checked.

**The commit joins them, and the join is checked.** A verification summary for
some well-gated commit attached to an artifact built from an ungated one
verifies perfectly as two separate attestations; only comparing the commit in
the provenance against the commit in the summary catches it. RollOps does that
whenever both are configured, and says "not joined to the build" in the deploy
log when it cannot.

Both are opt-in and compose. Setting only the key keeps the previous behaviour
exactly; the startup log says which checks are in force.

| Variable | Effect |
|---|---|
| `ROLLOPS_COSIGN_KEY` | public key for keyed verification |
| `ROLLOPS_COSIGN_IDENTITY` / `ROLLOPS_COSIGN_ISSUER` | keyless verification |
| `ROLLOPS_PROVENANCE_BUILDERS` | comma-separated builder ids that may vouch for a deployable artifact |
| `ROLLOPS_PROVENANCE_REQUIRE_REPROVED` | reject artifacts whose source checks were inherited rather than run |
| `ROLLOPS_ARTIFACT_GATE` | `off` turns off this deploy-time gate for every image, while the settings above keep admitting declared releases. Any other value enforces. |
| `ROLLOPS_SOURCE_GATES` | comma-separated source-gate verifier ids whose summary is acceptable |
| `ROLLOPS_SOURCE_KEYS` | comma-separated base64 ed25519 public keys of those gates, as `warden key show` prints them |
| `ROLLOPS_SOURCE_REQUIRE_LEVELS` | verification levels the summary must claim, e.g. `WARDEN_SOURCE_SIGNED` |

A trailing `@` matches any version, so `…/kiln@` accepts every release without
a policy change on each one.

### What is checked

RollOps reads the SLSA predicates itself rather than importing types from any
build tool: the formats are standards, and a CD system that could only verify
one builder's output would be the wrong shape. It works with kiln, with
GitHub's SLSA generator, or anything else emitting the spec.

- the attestations are authenticated by the configured key or identity
- `runDetails.builder.id` is in the allowed list — this matters, because cosign
  proves a trusted key signed *an* attestation, not what it says
- the provenance names a source commit
- the summary carries a valid signature from one of the configured gate keys —
  checked with ed25519 directly, not through cosign, because a cosign check
  would verify the courier rather than the gate
- the summary's verifier is an allowed gate, its verdict is `PASSED`, and it
  reaches any required levels
- the commit in the summary is the commit in the provenance

An image commonly carries several attestations — an SBOM beside its provenance,
a second from a rebuild, one left by an older tool version. Any single
statement satisfying the policy is enough; requiring all of them would let one
stale entry block every deploy of an otherwise good artifact.

The `keyid` in a signature is a hint for selecting a key from the roster, never
an authorisation: it is attacker-controlled metadata, so every configured key
is tried and only a real signature passes.

Setting builders or gates with no key is refused at startup rather
than accepted: a verifier with nothing to authenticate against would fail every
deploy, which reads as a broken pipeline rather than the misconfiguration it is.
