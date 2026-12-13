# Threat model: the delivery chain

- **Status:** v1, 2026-12-11 (F6 and F7 added from the tokenops-team analysis, verified here), read against rollops `main` at `68166ec`, kiln
  `v0.12.0` (the version the boxes run) and kiln `main` at `21ec7e0`.
- **Scope:** the whole chain from a developer or agent session to production,
  not RollOps alone. Kiln's internals are modelled in
  [kiln `docs/threat-model.md`](https://github.com/klarlabs-studio/kiln/blob/main/docs/threat-model.md).
  This document links to its rows (`kiln B2-I2` and so on) instead of
  repeating them.
- **Method:** STRIDE per trust boundary, plus a credential inventory. Every
  claim is marked **[verified]** (read from a file, a setting or the API on the
  date above, with the command or `file:line`), or **[unverified]** (inferred,
  not reproduced). Checks against the cluster were read-only: `get`, `list`,
  `auth can-i`, `auth whoami`. No Secret values were read.
- **Redaction:** this repository is public. Hostnames, addresses, certificate
  fingerprints, App and installation IDs, and tenant names are left out on
  purpose.

## The principle under test

> **Kiln builds and signs; only RollOps touches production.**

The chain meets this principle only if the boundary between them holds in both
directions:

1. Nothing on the build side (sessions, warden, kiln boxes) holds a credential
   that can change production.
2. RollOps admits only what the build side signed, and it holds no more
   power over production than deploying requires.

Today neither direction holds. See [F1](#f1-every-build-and-every-agent-session-is-cluster-admin-on-production)
and [F2](#f2-rollopsd-is-cluster-admin-equivalent-and-can-read-the-key-it-trusts).

## 1. The chain

```mermaid
flowchart LR
  subgraph Mac["The operator's Mac: one macOS user"]
    S["Sessions<br/>human shell, netrun agent worktrees,<br/>MCP servers (kubectl-mcp)"]
    W["warden<br/>pre-push gate,<br/>signed git notes"]
    K["8 kiln boxes<br/>launchd de.klarlabs.kiln.&lt;name&gt;<br/>kiln 0.12.0"]
    C[("~/.kube/config and copies<br/>GitHub App key<br/>Docker creds, keychain<br/>warden key")]
  end
  GH["GitHub<br/>branches, protection,<br/>Apps incl. kl-kiln-ci"]
  REG[("ghcr.io")]
  subgraph Cluster["Production cluster (one k3s cluster)"]
    SIG[("Secret signing/cosign-key")]
    RO["rollopsd<br/>watch, admit, reconcile"]
    APPS["Workloads"]
  end

  S -- "B1: push" --> W
  W -- "B2: push + notes" --> GH
  GH -- "B3: fetch, App token" --> K
  K -- "B4: image + signature" --> REG
  K -. "B5: k8s://signing/cosign-key<br/>as system:masters" .-> SIG
  S -. "B5: kubectl, kubectl-mcp<br/>as system:masters" .-> APPS
  GH -- "B6: declarations, App token" --> RO
  REG -- "B6: digest, signature" --> RO
  RO -- "B7: apply" --> APPS
  K --- C
  S --- C
```

The dotted edges are the ones the principle forbids. Both exist today.

| Boundary | Crosses | What has to hold |
|---|---|---|
| **B1** Session → warden | Commits written by a person or an agent | The gate runs before the push and cannot be skipped silently |
| **B2** warden → GitHub | Commits, `refs/notes/warden`, the `warden/gate` status | A green gate on GitHub means warden actually passed this commit |
| **B3** GitHub → kiln box | Refs, PR fork-ness, App installation tokens | Kiln's own B1–B3 ([kiln §4](https://github.com/klarlabs-studio/kiln/blob/main/docs/threat-model.md#4-stride-per-boundary)) |
| **B4** Kiln box → ghcr | Image, cosign signature, SLSA provenance, warden VSA | Only commits that passed the gate are signed. The key signs nothing else. |
| **B5** Build side → production | Any credential that reaches the cluster | **Nothing crosses.** This is the principle. |
| **B6** GitHub + ghcr → rollopsd | Release declarations, digests, signatures | Admission verifies signature, builder, commit and source gate before anything enters the catalog ([ADR-0010](../adr/0010-git-declares-the-release-and-verification-admits-it.md), [ADR-0013](../adr/0013-a-watch-can-trust-its-own-signing-key.md)) |
| **B7** rollopsd → workloads | Applies, rollouts, routing | rollopsd's power is limited to what deploying needs, and its plans are audited (spec §40 INV-001, INV-005) |

## 2. Findings

Ranked by likelihood times impact for this deployment: one human owner, private
application repositories, and agents doing much of the writing. The realistic
attackers are **a compromised dependency or base image**, **a prompt-injected
agent session**, **malware on the Mac**, and **a compromised third-party
GitHub App**. They are not an insider or a fork author.

### F1. Every build and every agent session is cluster-admin on production

**Rating: Critical. Violates the principle (B5).**

- All 8 box plists set `KILN_COSIGN_KEY=k8s://signing/cosign-key`
  **[verified]** (`~/Library/LaunchAgents/de.klarlabs.kiln.*.plist`,
  `EnvironmentVariables`). cosign resolves `k8s://` through the default
  kubeconfig and its **current context**. The plists set no `KUBECONFIG`, so
  that is `~/.kube/config` **[verified]**.
- The current context of `~/.kube/config` is the production context
  **[verified]** (`kubectl config current-context`). `kubectl auth whoami`
  answers `system:admin` in group **`system:masters`**, and
  `kubectl auth can-i '*' '*' --all-namespaces` answers `yes` **[verified]**.
- All four contexts in that file name the same cluster, which has one
  `kube-system` UID, with the same client certificate **[verified]**. "The
  pet-medical context" is the whole production cluster, every tenant included.
- The same certificate is also in the kubeconfig that the agent sessions'
  `kubectl-mcp` server uses. That file is mode **`0644`**, readable by every
  local user **[verified]** (`ls -la ~/.kube/`; the server's `KUBECONFIG`
  in `~/.claude.json`). That server exposes `kubectl_apply`, `delete_resource`,
  `exec_in_pod` and `helm` install and uninstall tools. `~/.kube/` holds four
  more kubeconfig files, named as backups and older copies. One of them, a
  pre-rename copy, still authenticates to production as `system:masters`
  with the same certificate **[verified]**. The other three set no current
  context and were not probed.
- `system:masters` is not subject to RBAC. The certificate cannot be revoked
  by deleting a binding. Revoking it means rotating the k3s client CA
  **[verified for k8s semantics; rotation procedure unverified for this cluster]**.

**Who can reach it.** Kiln runs every job as the operator's user, in a
worktree that is "isolation, not a sandbox"
([kiln B2](https://github.com/klarlabs-studio/kiln/blob/main/docs/threat-model.md#b2-fork-pr-code--box)).
Kiln's env scrub removes credential *variables*
(`internal/infrastructure/execx/execx.go:240-271` at v0.12.0) but leaves
`HOME` and the filesystem alone. `KILN_COSIGN_KEY` and
`KILN_GITHUB_APP_KEY_FILE` match no scrub marker, so even fork gates can read
them. They hold references, not secrets, but they tell gate code where the
key material is **[verified, code]**. So these can all reach
`~/.kube/config`:

| Code | Runs with | Reaches `~/.kube/config` |
|---|---|---|
| A dependency, `Dockerfile` step, test or goreleaser hook in a **push or tag** build | Full secrets (`isolation.go:92-93`) | Yes **[unverified: follows from same uid; not reproduced]** |
| A **same-repo PR** gate (any branch an agent pushes) | Scrubbed env, same uid and `HOME` (`isolation.go:98`) | Yes **[unverified, as above]** |
| A **fork PR** gate | Scrubbed env, same uid | Yes, but forks are closed today (see F4) |
| Any **agent session** or MCP server on the Mac | The user's full environment | Yes **[verified]**: it is the default context |

**Impact.** Anyone in the first row can read every Secret in the cluster
(including the signing key itself), run privileged pods on the nodes, and
change any workload without RollOps, without a plan and without an audit
event. That bypasses INV-001, INV-004, INV-005 and INV-012 at the cluster,
below RollOps's reach.

### F2. rollopsd is cluster-admin-equivalent and can read the key it trusts

**Rating: High (B6, B7).**

- The `rollopsd` ClusterRole (`deploy/kubernetes/rollopsd-infra.yaml:132-230`)
  grants no `secrets` verbs, and `auth can-i get secrets -n signing
  --as=system:serviceaccount:rollops-system:rollopsd` answers `no`
  **[verified]**. But it grants `create` on `pods` and `deployments` in
  every namespace, and `patch` on `namespaces`:
  `can-i create pods -n signing` = yes, `can-i create pods -n kube-system` =
  yes, `can-i patch namespaces` = yes **[verified]**.
- Neither `signing` nor `kube-system` carries a Pod Security Admission label
  **[verified]** (`kubectl get ns --show-labels`). A pod that rollopsd creates
  can mount `signing/cosign-key`, or run privileged with a `hostPath` in
  `kube-system`.
- Effect: anyone who controls rollopsd's service account token or its process
  can read the fleet signing key and become root on a node. RollOps can then
  sign artifacts that its own admission (ADR-0010) will accept. The signer and
  the verifier are not separated.
- The comment at `rollopsd-infra.yaml:16` says rollopsd must not widen its own
  ClusterRole. `create pods` anywhere, with no admission policy, is a wider
  path to the same place.

### F3. The `warden/gate` check proves less than it appears to

**Rating: High (B2, B6).**

- Branch protection on `main` of every box repository requires the status
  `warden/gate` with **`app_id: null`** **[verified]** (`gh api
  repos/<org>/<repo>/branches/main/protection`). Any principal that can write
  a commit status can satisfy it: the owner's `repo`-scoped `gh` token, the
  `kl-kiln-ci` App (`statuses: write`, installed on **all** repositories),
  or a build that has stolen its App key (F5).
- The same repositories require **no reviews**, and `enforce_admins` is
  **false** **[verified]**. In `armada`, the ruleset "Protected Main" exists
  but is **disabled** **[verified]**.
- On the RollOps side, admission does not ask for the gate's evidence.
  `ROLLOPS_SOURCE_GATES` and `ROLLOPS_SOURCE_KEYS` are unset in the live
  Deployment and in `deploy/kubernetes/rollopsd-deployment.yaml`
  **[verified]**. So the carried warden VSA (kiln B5-S2) is not required.
  `ROLLOPS_ARTIFACT_GATE=off` (`rollopsd-deployment.yaml:175`) turns off the
  deploy-time gate for every watch (`internal/boot/boot.go:141-149`). It is
  off because of ADR-0013's per-watch key (`docs/image-automation.md:77`).
- `KILN_TRUSTED_KEYS` in every plist is this Mac's own warden key
  **[verified]** (`warden key show`). A warden note says "the gate passed
  on this Mac". It does not say who wrote the commit. An agent session's push
  produces a trusted note just as a human's does. That is by design. It is
  worth stating, because "warden-validated" is not "reviewed".

### F4. The boxes run a kiln that lacks eleven security fixes

**Rating: High (B3, B4).**

- `kiln --version` = **0.12.0** on every box **[verified]**. `kiln-box`
  (the `pet-medical` wrapper) runs the same binary. Kiln `main` is 11 commits
  ahead of **v0.13.0** **[verified]** (`gh api .../compare/v0.13.0...main`),
  and all eleven are security fixes from kiln's own threat model. None of them
  is in any release:

  | kiln fix | Closes | Relevance here |
  |---|---|---|
  | #149 fork PRs run only after approval | kiln B2-E5, issue #140 | Not reachable today (below) |
  | #150 git hooks and fsmonitor off in every process | kiln B2-E1 (reproduced) | A same-repo PR gate can plant a hook that the next push build runs **with the key** |
  | #152, #157 untrusted runs don't write what signed builds read; one Go cache per box | kiln B2-T1, B2-T2 | Poisoned input to a signed build, across boxes |
  | #155 App tokens scoped to the box's repository | kiln B4-E2 | One build's token writes to every repository (F5) |
  | #151, #153, #158 push authority = watched tip; no replay; tags only at the tip | kiln B1-E1, B1-T1, B3-E2 | Old or feature-branch builds move `:latest` |
  | #154 policy pins source repo and refs | kiln B5-E1 | RollOps can't tell a release build from a branch build |

- **The fork path is closed today by settings, not by kiln** **[verified]**:
  all 8 box repositories are private, `allow_forking=false`, and the org has
  `members_can_fork_private_repositories=false` with one member. If any of
  those changes, every open fork PR runs as the owner's user, with F1 in reach.
  This is kiln issue #140, which is fixed on `main` but unreleased.
- Kiln's [threat model](https://github.com/klarlabs-studio/kiln/blob/main/docs/threat-model.md#the-top-five-risks)
  ranks these. They matter more here because of F1: the box's "on-disk
  credentials" (kiln B2-I2) include cluster-admin on production.

### F5. One Mac is a single point of failure and holds every credential

**Rating: High for confidentiality, Medium for availability.**

- Everything on the build side runs as **one macOS user**: the owner's shell,
  every agent session (netrun worktrees under `~/.netrun`), every MCP server,
  all 8 boxes, and warden **[verified]** (`launchctl list`, plists without
  `UserName`). The credential inventory (§3) is the whole blast radius of one
  compromised process.
- **Availability:** if the Mac is off, asleep or broken, no box polls, so no
  `warden/gate` status is posted. `main` cannot merge, and nothing new is
  signed or released. Production keeps running, because rollopsd is in the
  cluster. That is the one property here that already holds the principle.
  Recovery needs the App key, the signing key path and the plists rebuilt on
  another machine **[unverified: no documented restore procedure found]**.
- `~/.config/kiln/cosign.key` is an encrypted cosign private key whose public
  half matches **neither** the fleet key (`rollopsd-cosign` ConfigMap) nor
  kraftsport-coach's release key (`rollopsd-watch-keys`) **[verified by
  comparing public keys]**. What it signs, if anything, is **[unverified]**.
  An orphaned signing key is a liability.

### F6. Kiln pushes to ghcr as the owner's personal account

**Rating: High (B4). Raised by the tokenops-team analysis, verified here.**

- The Mac has exactly one `ghcr.io` login, in Docker Desktop's credential
  store, and it belongs to the owner's **personal** GitHub account
  **[verified: `docker-credential-desktop list`, account names only; the
  token and its scopes were not read]**.
- The boxes that publish images push with it: **pet-medical,
  kraftsport-coach, vorhut and nox-intelligence** (`publish:` on `tag` in
  each box's `.kiln.yaml`) **[verified]**. armada, dispatch and skene have
  publishing off. tokenops-team publishes from GitHub Actions with the
  workflow's own token, so no registry credential is on the box
  **[verified, from the `.kiln.yaml` comments]**.
- Any process of the user can use it. Kiln scrubs `DOCKER_CONFIG` and
  `DOCKER_AUTH_CONFIG` from untrusted runs (`execx.go:258-259`), but the
  default `~/.docker/config.json` and the `docker-credential-desktop` helper
  on `PATH` are untouched. `list` answered without a prompt, and `get` very
  likely does too **[`get` not run]**. On kiln 0.12.0 that includes
  same-repo PR gates, and fork gates if forking were opened (F4).
- Blast radius: whatever the owner's personal token can do, which is at least
  push to every package the owner can write, in every org, plus whatever
  else the token's scopes allow. Combined with F1 (the key) this is "sign and
  push anything".
- **What GHCR accepts** (GitHub docs, *Introduction to GitHub Packages*,
  *Working with the Container registry*, *About permissions for GitHub
  Packages*; read 2026-12-11): "GitHub Packages only supports authentication
  using a personal access token (classic)", plus `GITHUB_TOKEN` inside
  Actions for packages linked to the workflow's repository.
- **GitHub App installation tokens: unclear, and the docs point to no.** No
  official page says an installation token works for `docker login ghcr.io`
  outside Actions, and none explicitly says it is refused. The App
  permissions reference and *Choosing permissions for a GitHub App* say
  nothing about the Container registry. No changelog entry or community
  report of a working push was found **[documentation only; no test push,
  no token created]**. Separately, the `kl-kiln-ci` installation has **no
  `packages` permission** today **[verified: installation permissions are
  `checks`, `contents`, `metadata`, `pull_requests`, `statuses`]**.
- **Owner decision (2026-12-11): accepted risk.** Push stays on the owner's
  docker login. A machine account was considered and rejected (operational
  cost). A self-hosted registry and loading images directly onto the nodes
  were rejected too: ghcr stays, packages stay private, and the cluster pulls
  with per-namespace pull secrets.
- **The accepted blast radius:** any process of the owner's macOS user, and
  so any build on kiln 0.12.0, can push to **every package the owner's
  personal account can write, in every org**, and can use the token's other
  scopes. With F1 that is "sign and push anything". After F1 is closed
  (§6.2), a pushed image without a valid per-repository signature is
  refused **only for declarations that are verified (F7)**. So M12 is what
  bounds this accepted risk.
- **Revisit when** GitHub documents installation tokens (or another
  short-lived credential) for ghcr pushes outside Actions. That becomes the
  target state: a short-lived token minted per push by the box, with no
  personal token on the machine.

### F7. Most live declarations are deployed without any signature check

**Rating: High (B6). Raised by the tokenops-team analysis, verified and
widened here.**

- No live watch reads `deploy/rollops.yaml` any more. The mounted fleet watch
  configuration (`rollopsd-watch-v1-fleet`) points every watch at
  `.rollops/v1/*.json` declarations **[verified]**. The legacy
  `RolloutConfig` format could not express signature verification anyway: its
  only `verification` field is rollout-state depth (`shallow|detect|full`,
  `internal/config/config.go:66`) **[verified]**.
- rollopsd checks a signature in exactly three places: admission of a
  declaration that carries a `release:` block
  (`internal/app/deploy/declared_release.go:105-134`), admission of an image
  automation candidate (`internal/app/deploy/image_update.go:88`), and the
  deploy-time artifact gate, which is **off** (F3) **[verified]**. A
  declaration that only names a `releaseId` returns before admission
  (`declared_release.go:64-65`) **[verified]**. That release was registered
  through the API or the cutover, and nothing verified it.
- Read from `main` of every watched repository on 2026-12-11 **[verified]**:

  | Watch | Declarations | Verified at admission | Key |
  |---|---|---|---|
  | kraftsport-coach | 6 | **3** (api, web, marketing site); 3 data stores by `releaseId` | Its own key through `admissionKeyFile` (ADR-0013), matching `deploy/cosign-release.pub` in that repository **[verified by comparing public keys]** |
  | vorhut | 11 | **7** (all first-party services); 4 data stores by `releaseId` | Fleet key |
  | pet-medical | 6 | **3** (server, ai, web); 3 by `releaseId` | Fleet key |
  | noxintel | 1 | **1** | Fleet key |
  | brotwerk, klarlabs, website, pet-medical-www, armada, rollops, tokenops-team, ghostline, gophers-scheduler | 15 | **0**, all by `releaseId` | Not used |
  | **Total** | **37** | **14** | |

- So for tokenops-team, as the analysis said, signing protects nothing. The
  same holds for eight other watches, including rollopsd's own release
  (`rollops` watch, in `detect` mode). Third-party data stores (Postgres,
  Redis, MinIO) are never signed by us. They need either a digest pin plus a
  vendor signature policy or an explicit allowlist. Today they pass because
  nothing is checked.
- A related path to confirm: `findDeclared` (`declared_release.go:183`)
  reuses an existing catalog release that matches a declaration *before*
  admission runs (`declared_release.go:89-96`). If an unverified API-registered
  release matches a later `release:` declaration, the declaration may be
  served without a signature check **[unverified: read from code, not
  tested]**.
- **Fix:** every first-party workload moves to `release:` declarations
  (image automation then keeps them current). Then re-enable the deploy-time
  gate (M6) so `releaseId`-only and API-registered releases are checked at
  deploy too, with a reviewed allowlist for third-party images. Until then,
  the honest statement is: "a valid signature is required for 14 of 37
  workloads".

### Lower-rated observations

| ID | Observation | Evidence |
|---|---|---|
| L1 | Third-party Apps hold write access across **all** repositories of the org (`claude`, `cursor`, `chatgpt-codex-connector`: `contents`, `workflows`, `actions` write). With F3, a compromise of any of them can merge to `main`. | `gh api orgs/<org>/installations` **[verified]** |
| L2 | rollopsd's own Git App (`rollopsd-klarlabs-studio`) is scoped to selected repositories with `contents` and `pull_requests` write. That is correctly narrow. | same **[verified]** |
| L3 | The live rollopsd image matches the reviewed manifest pin on `main` (`v1.2.3@sha256:4d5b…`), so there is no drift between Git and the cluster. | `rollopsd-deployment.yaml:71` vs the live Deployment **[verified]** |
| L4 | The owner's `gh` token carries `delete_repo` and `workflow`, and any session can read it from the keyring. | `gh auth status` **[verified]** |
| L5 | The warden private key's location on disk, and so whether a build can read it, was not found. Kiln's model assumes it can (kiln §6). | **[unverified]** |

## 3. Credential inventory

"Readable by" means "can obtain the value", not "is meant to". *Same uid*
means every session, MCP server, box run and build step on the Mac.

| # | Credential | Where it lives | Readable by | Blast radius |
|---|---|---|---|---|
| C1 | **Cluster admin client cert** (`system:masters`) | `~/.kube/config` (0600), an older copy that still works, three more unprobed files, and the agent kubeconfig at **0644** | Same uid; the agent copy by **any local user** | **Everything in production**, every tenant. Not revocable by RBAC. |
| C2 | **Fleet cosign signing key** | Secret `signing/cosign-key` in the production cluster (2 keys) | Holders of C1; any SA that can create pods in `signing` (rollopsd, F2) | Signs images and provenance that RollOps admits for every watch without its own key |
| C3 | Fleet cosign public key | ConfigMap `rollops-system/rollopsd-cosign` | Public by nature | — |
| C4 | Per-watch admission key (ADR-0013) | ConfigMap `rollopsd-watch-keys`; private half on the release workstation **[unverified where]** | — / the owner | One watch's releases |
| C5 | **kl-kiln-ci GitHub App private key** | `~/.config/kiln/github-app.pem` (0600), path in every plist | Same uid | Installation tokens for **all** org repositories: `contents`, `checks`, `statuses` write. With F3, merge to any `main`. |
| C6 | **ghcr push credential: the owner's personal docker login** (F6, accepted risk) | Docker Desktop credential store, the only `ghcr.io` login | Same uid, through `docker-credential-desktop` (`list` answered without a prompt) | Every package the personal account can write, in every org, plus the token's other scopes **[scopes not read]** |
| C7 | Box build secrets (`NODE_AUTH_TOKEN` for the pet-medical box) | Login keychain item `kiln/<box>`, ACL `/usr/bin/security` | Same uid, through `security` without a prompt | npm registry scope of that token **[unverified]** |
| C8 | Warden signing key | Warden's key store **[unverified location]** | Same uid **[unverified]** | Forges "gate passed" notes; useless against F3 anyway, since the status isn't bound |
| C9 | Orphan cosign key | `~/.config/kiln/cosign.key` (0600, encrypted) | Same uid, plus its password | Unknown (F5) |
| C10 | Owner's `gh` token | macOS keyring | Same uid | Every repository, including `delete_repo` and `workflow` |
| C11 | rollopsd Git App key | Secret `rollops-system/rollopsd-git`, mounted at `/etc/rollops/git` | rollopsd; C1 holders | Selected repositories, `contents` and `pull_requests` write |
| C12 | rollopsd registry token | Secret `rollopsd-registry` | rollopsd; C1 holders | Pull (and push, if the token is broader **[unverified]**) on ghcr |
| C13 | rollopsd admin token, UI password, mTLS CA and client certs | Secrets `rollopsd-secrets`, `rollopsd-ca`, `rollopsd-client-*` | rollopsd; C1 holders | Full RollOps API; see [`docs/authentication.md`](../authentication.md), [`docs/mcp-tokens.md`](../mcp-tokens.md) |
| C14 | rollopsd service account token | Projected into the pod | rollopsd | Cluster-admin-equivalent (F2) |

## 4. STRIDE per boundary

Kiln-internal threats on B3 and B4 are in kiln's model and are not repeated
here. Rows reference findings above.

| Boundary | S | T | R | I | D | E |
|---|---|---|---|---|---|---|
| **B1** Session → warden | An agent pushes as the owner: one git identity for human and agent (by design) | `--no-verify` skips the hook locally. GitHub can't tell, because the status is unbound (F3). | Commits don't say whether an agent wrote them **[unverified: netrun trailers not checked]** | Sessions hold C1 and C10 in their environment (F1, F5) | — | A prompt-injected session has **cluster-admin through kubectl-mcp** (F1) |
| **B2** warden → GitHub | **Anyone with `statuses: write` posts `warden/gate`** (F3) | Notes are signed by this Mac's key, which is pinned in boxes (`KILN_TRUSTED_KEYS`) | No required reviews; admins bypass (F3) | — | Mac down → no status → no merges (F5) | Third-party Apps with all-repo write (L1) |
| **B3** GitHub → box | Kiln B1 | Hooks planted in the box clone by a PR gate (kiln B2-E1; fixed on kiln `main`, not released; F4) | Kiln B3-R1 | **A gate reads `~/.kube/config` and the App key** (F1, kiln B2-I2) | Kiln B2-D1; load (kiln ADR-0003) | Same-repo PR code reaches the next signed build (F4) |
| **B4** Box → ghcr | Signing key fetched from prod with C1 (F1) | Poisoned cache in signed builds (F4, kiln B2-T1) | SLSA provenance and the carried VSA name the commit (kiln B4-S1) | Signing key passes through the box's process memory and is reachable through C1 | ghcr outage stops releases only | A build can push any tag (C6) |
| **B5** Build side → prod | **C1 makes every build principal `system:admin`** | Any workload changed directly, without RollOps | **No RollOps audit** for direct `kubectl` changes. k8s audit logging on k3s **[unverified]**. | Every Secret in the cluster | `kubectl delete` of anything | **Total.** This is the principle's boundary, and it is open. |
| **B6** GitHub + ghcr → rollopsd | Admission verifies the fleet or per-watch key and builder (ADR-0010, ADR-0013). Source gate not required (F3). | A declaration merged through an unbound gate (F3) | Events and audit in rollopsd (INV-005, INV-013) | rollopsd holds C11–C13 | One unreachable watch must not stop the daemon (AGENTS.md) | Verifier can read the signing key (F2) |
| **B7** rollopsd → workloads | — | Deploy-time artifact gate off fleet-wide (F3) | Plans and events audited | rollopsd can mount any Secret (F2) | Can't `delete` Deployments (good); can patch to zero | **`create pods` in `kube-system`, no PSA** (F2) |

### B2. GitHub Actions provenance signing

| STRIDE | Exposure | Control and evidence |
|---|---|---|
| I, T | The scheduled and manually dispatched remediation job calls the shared workflow at mutable `@main`, inherits repository secrets, and grants `contents: write` and `pull-requests: write` (`.github/workflows/nox-remediate.yml:6-18`). Code at that ref can access `WARDEN_SIGNING_KEY` if configured. The key signs CI provenance for `main` (`.github/workflows/provenance-main.yml:94-111`, `.warden.yaml:12-16,25-27`). Exposure is **[verified]** from the workflow files. Actual key access is **[unverified]**. | Pin the reusable workflow to a full commit SHA and pass only the secrets it needs. **Untested** and pending in the organization rollout. [rollops#389](https://github.com/klarlabs-studio/rollops/issues/389), [klarlabs-studio/.github#100](https://github.com/klarlabs-studio/.github/issues/100) |

### B7. rollopsd control plane and observability

These rows cover requests into rollopsd that can control workloads or reveal
their state. Reachability is based on the checked-in listener and manifests.
Live ingress and network policy are **[unverified]**.

| Surface | STRIDE and exposure | Control and evidence |
|---|---|---|
| MCP listener | S, E. `ROLLOPS_MCP_ADDR` enables a separate listener. A loopback bind is directly reachable by callers in the same network namespace. A non-loopback bind is reachable wherever network routing and filtering permit. The checked-in Kubernetes Deployment and Service only configure the API listener (`deploy/kubernetes/rollopsd-deployment.yaml:112-176`, `deploy/kubernetes/rollopsd-infra.yaml:273-283`). | Non-loopback binds require TLS. A configured client CA requires a verified client certificate (`cmd/rollopsd/main.go:319-340,421-458`, `internal/servertls/servertls.go:113-137`). `cmd/rollopsd/hardening_test.go:20,41` covers bind classification and the TLS guard. `internal/servertls/servertls_test.go:116,234` covers TLS 1.3 and client-auth configuration. MCP-specific TLS handshake and manifest reachability are **Untested**. |
| MCP caller and tools | S, T, E. The daemon registers 27 `rollops.*` tools. `apply_plan` admits an exact stored plan for immediate or scheduled execution, and `rollback_deployment` requests restoration of the previous promoted deployment. `promote_deployment` runs the verification and promotion gates, `resume_deployment` can restart progression, and `execute_retirement` can remove a workload. `plan_deployment` stores the proposal, including an optional automatic rollback setting (`internal/mcp/catalog.go:141-252`, `internal/api/catalog/deployments.go:154-176,565-586`). | `ROLLOPS_MCP_TOKENS_FILE` takes precedence over `ROLLOPS_MCP_TOKENS` and maps bearers to named agent principals. Startup load failure leaves an empty token map. The transport rejects absent or unknown tokens before tool dispatch, then the adapter passes the resolved principal to the same catalog RBAC as REST (`cmd/rollopsd/main.go:133-164,745-776`, `internal/mcp/auth.go:55-87`, `internal/mcp/catalog.go:255-265`, `internal/api/catalog/service.go:60-84`). `cmd/rollopsd/mcptokens_test.go:18-109` covers token loading. `internal/mcp/auth_test.go:41,117` covers fail-closed auth and per-caller identity on real HTTP POSTs. `internal/mcp/catalog_test.go:96-121,316-395` covers registered tools and exercises apply, review, promotion, and rollback rejection in handler tests. Successful rollback through MCP is **Untested**. The shared rollback success path is covered by `internal/api/catalog/deployment_parity_test.go:572-608`. |
| `GET /metrics` | I. Anyone who can reach the API/UI listener can scrape without a bearer token or client certificate. The checked-in Kubernetes Service makes it available to in-cluster callers with network access, including the configured Prometheus scraper (`cmd/rollopsd/main.go:75,168-173,205-241`, `deploy/kubernetes/rollopsd-deployment.yaml:112-127`, `deploy/kubernetes/rollopsd-infra.yaml:273-283`, `deploy/kubernetes/rollopsd-monitoring.yaml:17-30`). | The private registry exposes aggregate reconcile latency and drift counts, `result` counts for `insync`, `drift`, `reconciled`, `waiting_dependency` and `error`, `outcome` counts for `promoted` and `rolled-back`, and the age of the oldest deploying or verifying target. The histogram also has Prometheus's `le` bucket label. No labels name projects, environments, repositories, targets, or deployment IDs. The values still reveal aggregate activity and deployment state (`internal/metrics/metrics.go:25-58`, `internal/reconcile/metrics.go:27-80`, `internal/rollout/model.go:20-41`). `internal/metrics/metrics_test.go:21` covers scrape output and `internal/reconcile/metrics_test.go:31,70` covers aggregation. The daemon's `/metrics` exemption from bearer and client-cert checks and ingress filtering are **Untested**. |
| REST catalog, all 36 `routes.add` registrations | S, T, I, D, E. All route groups below share the API listener. A caller can probe catalog state, submit mutations, or try to spoof the caller, resource ID or replay key (`internal/api/catalog/http.go:22-198`). | Bearer auth resolves the bootstrap admin or an identity from configured OIDC, and a configured client CA also requires a verified client cert. Catalog authentication validates the principal before dispatch, including for unknown methods or paths under a registered resource. Service methods check operation-specific RBAC (`cmd/rollopsd/main.go:116-129,205-217,460-479`, `internal/api/server.go:50-80`, `internal/api/catalog/http.go:186-199`, `internal/api/catalog/service.go:60-84`). `cmd/rollopsd/tls_integration_test.go:126`, `internal/api/server_test.go:41`, `internal/api/oidc_test.go:16,46`, and `internal/api/catalog/parity_test.go:162-194` cover these guards. POSTs have a 1 MiB body cap, reject invalid JSON and check path/body ID and replay-key consistency where those bindings are present (`internal/api/catalog/http.go:230-244,254-302`). `internal/api/catalog/parity_test.go:162-194` covers invalid input and replay-key mismatch. The size cap and conflicting path/body IDs are **Untested**. |
| REST catalog resources (12 routes) | I, T. List or get projects, environments, artifacts and releases, or create/register them (`internal/api/catalog/http.go:23-66,97-104`). | The service requires global status permission for reads and catalog management permission for writes (`internal/api/catalog/resources.go:20-38,116-143,194-308`). `internal/api/catalog/parity_test.go:162-215` covers project access, creation and replay. `internal/api/catalog/deployment_parity_test.go:160-233` covers environment input validation, redaction of environment values, resource reads and release replay. Artifact registration via HTTP is **Untested**. |
| REST fleet and target history (5 routes) | I. `GET /v1/target-groups`, `/v1/target-drift`, `/v1/targets/{ref}/history`, `/v1/recent-target-activity`, and `/v1/target-history` expose fleet and deployment history (`internal/api/catalog/http.go:77-96`). | Fleet checks global or target-scoped status grants. History also supports a reviewed environment scope for typed records. Drift and recent activity require a global status grant (`internal/api/catalog/fleet.go:15-32`, `internal/api/catalog/target_history.go:19-127`, `internal/api/catalog/drift.go:16-20`, `internal/api/catalog/recent_target_activity.go:15-19`). See `internal/api/catalog/deployment_parity_test.go:426-466`, `internal/api/catalog/target_history_test.go:22`, and `internal/mcp/catalog_test.go:368-385` (recent activity REST/MCP parity). |
| REST deployment and freeze (19 routes) | T, I, D, E. Plan/list deployments for an environment, get plans, deployments, events, retirement receipts and verification runs, apply/review/retire plans, and verify/promote/rollback/cancel/pause/resume deployments or plan their retirement. `POST /v1/freeze` toggles the emergency freeze (`internal/api/catalog/http.go:22,67-76,105-185`). | Scoped RBAC gates plan, apply, review and lifecycle actions. Apply checks the stored plan hash and retirement execution checks retirement authority. Freeze requires the global freeze permission (`internal/api/catalog/deployments.go:59-174,278-290,327-349,522-613`, `internal/api/catalog/retirement.go:16-74`, `internal/api/catalog/freeze.go:12-18`). `internal/api/catalog/deployment_parity_test.go:235-608` covers plan-only behavior, apply/review gates, stale hashes, event access, verification and rollback. `internal/api/catalog/retirement_test.go:45` covers the service's scoped authority and independent review, while `internal/api/catalog/parity_test.go:93-142` covers REST retirement dispatch and freeze RBAC. `internal/grpcapi/canary_deployment_test.go:101-172` exercises REST pause and gRPC resume. Successful REST retirement, cancel and resume are **Untested**. |

## 5. Mitigations, ranked

Each mitigation names the finding it closes and whether it needs an **owner
decision** (a trade-off only the owner can make) or is **mechanical** (do it).
None of these was applied while writing this document.

| # | Mitigation | Closes | Effort | Owner decision |
|---|---|---|---|---|
| **M1** | **Take the signing key out of the cluster: per-repository cosign keys under SOPS + age** (owner decision, §6.2). Each repository has its own cosign key, committed encrypted as `.kiln/cosign.key.enc`. The age identity is in the keychain of the dedicated box user (M3), outside every build workspace. The cluster keeps only public keys, one per watch (ADR-0013). The fleet key in `signing/cosign-key` is treated as exposed: it stops being trusted, and it is deleted. | F1 (signing half), F2 (key half) | M | **Decided.** Still open (§6.4): one age identity per repository or one per box user; Secure Enclave or keychain; RollOps key lists for rotation overlap. |
| **M2** | **Remove production credentials from the build and session side.** Change `current-context` away from production. Delete the old and backup copies once the owner has confirmed they aren't needed, and `chmod 600` the agent kubeconfig now. Then issue a **non-`system:masters`** client identity per use: an `agent-readonly` identity (`get`, `list`, `watch`, no Secrets) for kubectl-mcp, and the owner's admin cert kept off-disk (in a password manager, loaded when needed). Rotate the k3s client CA so the old certificate stops working. | F1 | M | **Yes: whether agents get any write access to the cluster at all.** Recommendation: none. Agents change production through RollOps (INV-004), which [`docs/rbac-agent-deploy.yaml`](../rbac-agent-deploy.yaml) and [`docs/agent-operator.md`](../agent-operator.md) already describe. Rotating the CA means a maintenance window. |
| **M3** | **Isolate builds: a dedicated box user plus a disposable Linux VM per run** (owner decision, §6.3). The boxes run as a standard, non-admin macOS user that holds the age identities, the App key and ghcr push, and no kubeconfig. Every build and test runs in a fresh VM declared in the repository, which holds none of those. The host signs only the digest it computed. | F1, F4 (hooks, cache), F5 (in part) | L | **Decided.** Tool: Lima (§6.3). |
| **M4** | **Upgrade boxes to a kiln release that contains #149–#158.** Cut v0.14.0 from kiln `main`, then upgrade the Homebrew binary that all 8 plists call. | F4 | S | Mechanical once kiln is released. **Decision: whether to release before or after the remaining kiln issues** (mnemos records "threat-model findings are fixed before Kiln's own release is on hold"). |
| **M5** | **Bind the required check to its producer.** Set `app_id` of `warden/gate` to the kl-kiln-ci App on every box repository. Turn on `enforce_admins`. Re-enable armada's ruleset. Better, move all of it into one org ruleset so a new repository can't miss it. | F3 | S | **Yes: `enforce_admins` blocks the owner's own emergency merges.** Recommendation: enable it, and use a documented ruleset bypass for break-glass. |
| **M6** | **Make RollOps verify the gate's evidence.** Set `ROLLOPS_SOURCE_GATES` and `ROLLOPS_SOURCE_KEYS` so admission requires the carried warden VSA (kiln B5-S2). Pin the source repository and ref once kiln #154 is released (kiln B5-E1). Re-enable the deploy-time artifact gate once the per-watch key is honoured there too (the ADR-0013 follow-up that `docs/image-automation.md:77` calls for). | F3, F4 | M | **Yes: the artifact gate can refuse third-party images.** That needs an allowlist decision. |
| **M7** | **Shrink rollopsd's ClusterRole.** Replace cluster-wide `create pods` and `patch namespaces` with namespace-scoped Roles for the namespaces it manages. Label `kube-system`, `signing` and `rollops-system` `pod-security.kubernetes.io/enforce=restricted` (or `baseline` where a workload needs it). Add a Kyverno or ValidatingAdmissionPolicy that refuses rollopsd-created pods that mount Secrets outside their namespace. | F2 | M | **Yes: per-namespace RBAC means onboarding a namespace is a manual grant.** That is the trade-off ADR-0012 would need to record. |
| **M8** | **Rotate or remove the orphan `~/.config/kiln/cosign.key`.** Find out what it signs, and delete it if nothing does. | F5 | XS | Yes, because deleting a key the owner may still need can't be undone. |
| **M9** | **Narrow third-party Apps** (L1) to the repositories they are used on, and drop `workflows: write` where it isn't needed. | L1 | S | Yes: which repositories each assistant needs. |
| **M10** | **Write the box restore runbook** (new Mac: user, plists, App key, signing identity) and test it once. Consider a second build host later, but not before M1–M3. Otherwise the credentials only spread further. | F5 | S | No |
| **M11** | **ghcr push: accepted risk, bounded** (F6, owner decision). Keep the owner's login, but once M3 lands, keep it only in the box user's keychain or Docker store, never in a build workspace or the VM. Optional and cheap: a dedicated classic PAT of the owner's account with only `write:packages` for that store, instead of the general login. Move to App installation tokens if GitHub documents them for ghcr. | F6 (bounded, not closed) | XS | **Decided: accepted.** Open: the optional `write:packages`-only PAT. |
| **M12** | **Verify every workload** (F7): move first-party `releaseId`-only declarations to `release:` declarations, then turn the deploy-time gate on with an allowlist (digest plus vendor policy) for third-party images. | F7 | M | **Yes: the third-party allowlist, and whether `detect`-mode watches such as `rollops` need a signature too.** |

**Order:** see the migration order in §6.5. M2's first step (change
`current-context`, `chmod 600`) costs minutes and closes the widest door, so
it comes first whatever else is decided.

## 6. Target architecture

This section builds in the owner's decisions of 2026-12-11. It describes them;
it does not implement them. Each claim about a tool is marked like the rest of
this document.

### 6.1 Shape

```mermaid
flowchart LR
  subgraph Mac["Mac (later also a Linux host)"]
    subgraph Owner["owner user (admin)"]
      S["Sessions, agents,<br/>MCP servers<br/>no production kubeconfig"]
    end
    subgraph BoxUser["_kiln user (standard, no kubeconfig)"]
      K["kiln box<br/>fetch, orchestrate,<br/>digest, push, sign"]
      KC[("keychain:<br/>age identity per repo,<br/>App key, ghcr push login")]
      subgraph VM["disposable Lima VM per run"]
        B["provision → build → test<br/>no keys, no mounts,<br/>no host loopback"]
      end
    end
  end
  GH["GitHub<br/>.kiln/vm.yaml,<br/>.kiln/cosign.key.enc"]
  IMG[("ghcr: signed<br/>VM base images")]
  REG[("ghcr: app images")]
  subgraph Cluster["Production"]
    RO["rollopsd<br/>per-watch public keys"]
  end

  GH -- "watched-branch checkout" --> K
  IMG -- "pull + cosign verify" --> K
  K -- "copy source in" --> B
  B -- "OCI layout out" --> K
  KC --> K
  K -- "push digest K computed,<br/>sign, host provenance" --> REG
  REG --> RO
  S -- "PRs only" --> GH
```

No edge goes from the Mac to the cluster. That is the principle, drawn.

### 6.2 Signing: per-repository cosign keys under SOPS + age

**Decided by the owner:**

- Each repository has its own cosign key pair. The private key is committed
  encrypted with SOPS to an age recipient, as `.kiln/cosign.key.enc`.
- The age identity is a keychain item of the box user, outside every build
  workspace and outside every VM.
- The cluster holds only public keys: one `admissionKeyFile` per watch
  ([ADR-0013](../adr/0013-a-watch-can-trust-its-own-signing-key.md)). The fleet
  key goes away.

**Conditions this design needs in order to hold** (each one is a kiln change,
none exists today):

1. **Kiln reads `.kiln/cosign.key.enc` from the box's checkout of the watched
   branch, never from the commit under build.** It already treats `.kiln.yaml`
   this way (kiln `internal/boot/boot.go:253`, per kiln's threat model §3).
   Otherwise a PR head could substitute a key. RollOps would refuse the result,
   so that is not an admission bypass, but it would fail every release.
2. **Kiln decrypts in its own process.** It must not hand the identity to a
   `sops` subprocess through `SOPS_AGE_KEY`: an env var is readable by every
   child, and kiln's scrub matches `KEY` only in `PRIVATE_KEY` and friends
   (`execx.go:240-243`). The plaintext key exists only in memory, or in a
   `0600` file removed after `cosign sign`.
3. **The keychain item's ACL names the signed kiln binary, not
   `/usr/bin/security`.** Today's `kiln-box` wrapper reads build secrets
   through `/usr/bin/security`. Any process of that user can call it without
   a prompt **[verified: the wrapper's own setup comment uses `-T
   /usr/bin/security`]**. That pattern must not be reused for the age identity.

**What a per-repository key changes for RollOps:**

| Effect | Today (fleet key) | Per-repository key |
|---|---|---|
| A stolen signing key can deploy into | Every watch on the fleet key | Only the watches that pin that repository's public key |
| Where a watch's trust comes from | `ROLLOPS_COSIGN_KEY` | `admissionKeyFile` on **every** watch (ADR-0013) |
| Deploy-time artifact gate | Off fleet-wide (F3) | Must learn per-watch keys before it can be turned back on. That is the follow-up ADR-0013 names (`docs/image-automation.md:77`). It is a RollOps change. |
| Third-party images (databases, proxies) | Gate off, so they pass | Still need an allowlist or their vendors' keys before the gate goes on |
| Rotation | One key, one flag day | One flag day **per repository**. `admissionKeyFile` must hold exactly one PEM key today (`docs/image-automation.md`), so there is no overlap window. A key list per watch, mirroring kiln ADR 0001's `keys` list, is a RollOps amendment to ADR-0013. |
| Releases already admitted | — | Whether rollopsd re-verifies an admitted release at reconcile after its key is removed is **[unverified]**. It decides whether rotation can be "revoke now" or only "refuse new". |
| Watches that share a repository (one repository, two watches) | Fleet key covers both | Each watch needs the same key file. Easy to miss, so it should be a config check. |

**Rotation and history.** An encrypted key in Git stays in history forever.
Rotating the cosign key protects new releases. But if the age identity leaks,
every *historical* cosign key of that repository can be decrypted, so rotating
the age identity must go with removing every old public key from RollOps. Back
the age identities up offline (M10). Losing the Mac without a backup means
rotating every repository's key at once.

### 6.3 Build isolation: the Vagrant pattern, with Lima

**The pattern (owner decision):**

- **(a)** The VM is declared in the repository: `.kiln/vm.yaml`, a Lima
  template.
- **(b)** Base images are versioned in ghcr and signed like the application
  images.
- **(c)** Each run is up → provision with the repository's script →
  build/test → destroy. Nothing persists between runs or PRs.
- **(d)** The same image runs on the box, on a laptop, and later on a Linux
  host.

**The VM gets nothing:** no age identity, no kubeconfig, no keychain, no App
key, no ghcr push credential, no warden key, and no host mounts. The host
copies source in (`limactl copy`), and the build writes an OCI image layout to
a directory that the host copies out.

#### Tool rating against the pattern

| Criterion | Vagrant (real tool) | **Lima** | Tart |
|---|---|---|---|
| (a) VM declared in the repository | ✅ `Vagrantfile`, Ruby. A Ruby file *executes* when loaded, so a PR head that controls it runs code on the host. | ✅ YAML template, data rather than code. Kiln can validate it against an allowlist (below). | ⚠️ No declarative file. The VM is an OCI image plus CLI flags, so kiln would have to define the format. |
| (b) Versioned, signed base images in ghcr | ❌ Boxes come from the HCP Vagrant registry or a URL, with a checksum but no signature. There is no OCI support. | ⚠️ Images are a URL plus a `digest`. There is no native OCI pull **[unverified for v2.3]**. Kiln pulls the qcow2 as an OCI artifact (ORAS), runs `cosign verify`, then gives Lima the local file and its digest. | ✅ Native `tart pull`/`push` to OCI registries. Cosign signs the manifest like any image. |
| (c) Up → provision → build → destroy | ✅ `up`/`provision`/`destroy` | ✅ `create`/`start`/`shell`/`delete`. No mounts by default since v2.0 **[verified: `templates/default.yaml:61`]**. | ✅ `clone`/`run`/`delete`. Clones are copy-on-write, so they start fast. |
| (d) Same image on Mac and Linux | ❌ Boxes are per provider and per architecture. On Apple silicon the provider is VirtualBox ≥ 7.1 (arm64), VMware Fusion (plugin), Parallels (paid edition) or the community `vagrant-qemu` plugin. A Linux host would use libvirt, which is a different box. **[provider facts from knowledge; `vagrant-qemu` active Nov 2026: verified]** | ✅ macOS hosts through Virtualization.framework or QEMU, Linux hosts through QEMU/KVM, same qcow2 **[from knowledge]** | ❌ Apple silicon macOS hosts only (Virtualization.framework) |
| Licence and maintenance | `LICENSE` on the default branch is MIT, © IBM 2026 **[verified]**. The latest stable release is **2.4.9, 2025-08-21**; there have been only dev builds since **[verified]**. The licence that applies to 2.4.9 binaries (HashiCorp moved Vagrant to BSL 1.1 in 2023) is **[unverified]**. | Apache-2.0, v2.3.1 released 2026-12-07 **[verified]**; CNCF project **[from knowledge]** | FSL-1.1-ALv2, source-available, Apache-2.0 after two years; the `LICENSE` names OpenAI as copyright holder **[verified]**; v2.43.0, active **[verified]** |
| Fit for kiln | Low: Ruby runtime, plugins, a provider zoo, slow release cadence | **High** | Medium: the best image story, but Mac-only and not open source |

Across all three tools, **"the same image" means the same definition and
version, built once per architecture.** An arm64 Mac and an amd64 Linux
host cannot boot one disk. The base-image repository publishes a
multi-architecture index, and `.kiln/vm.yaml` pins the index digest. Each host
resolves its own architecture.

**Recommendation: Lima,** driven by kiln (`kiln vm`, a new executor),
with these controls. Without them the VM is a speed bump:

1. **Kiln reads `.kiln/vm.yaml` from the watched-branch checkout** (like
   `.kiln.yaml`), or validates it against an allowlist when it comes from the
   commit. Allowed: base-image digest, CPUs, memory, disk, provision script
   path. **Refused:** `mounts`, `portForwards`, `networks`, `ssh.forwardAgent`,
   `copyToHost`, `hostResolver` overrides, `containerd` user sockets,
   `provision` blocks that run as root at boot (the repository's script runs
   through `limactl shell` after boot instead).
2. **Base images are verified before boot.** `cosign verify` against the
   image repository's public key, then the digest is pinned in the rendered
   template. An unsigned or unpinned image fails the run.
3. **No host loopback.** In Lima's default user-mode network, the guest
   reaches the host's loopback as `host.lima.internal` (192.168.5.2), per
   Lima's documentation **[unverified on this host]**. On this Mac, that
   loopback serves kilnd (`127.0.0.1:8088`) and local MCP and agent servers.
   The template's network or an in-guest firewall must drop traffic to the host
   and to the tailnet, and allow only the registries and package mirrors the
   build needs.
4. **The host computes the digest.** The VM writes an OCI layout and the host
   copies it out. Kiln computes the manifest digest from the bytes, pushes them
   with its own credential, and signs **that** digest. It never signs a digest
   the VM reports. The host writes the SLSA provenance from facts the host
   holds: repository, the commit it checked out and copied in, builder ID, and
   the base-image digest as a resolved dependency.
5. **Caches are explicit.** A disposable VM loses the Go and npm caches. If
   speed demands one, it is a read-only volume that only push builds on the
   watched branch fill, the same rule as kiln #152 and #157. It is never written
   from a PR.

### 6.4 Design check against the findings: what remains

| Finding | Closed by the target? | What remains |
|---|---|---|
| F1 builds and sessions are cluster-admin | **Builds: yes.** The box user has no kubeconfig and the VM has nothing. **Sessions: no.** | M2 is still needed for the owner's user and the agent kubeconfig. The target says nothing about sessions. |
| F2 rollopsd can read the key it trusts | **Key half: yes.** The cluster holds public keys only. | rollopsd is still cluster-admin-equivalent (M7). |
| F3 unbound `warden/gate`, no source gate in admission | No | M5 and M6 are unchanged. A gate verdict produced in the VM is still the claim of code under test: a malicious test can always report success. |
| F4 old kiln | Partly. The VM removes the shared `.git` and cache paths (kiln B2-E1, B2-T1) for code in the VM. | Kiln's host-side fixes (#151, #153, #155, #158) are still needed: push authority, replay, token scope, tags at the tip. |
| F6 ghcr as the owner's personal account | No: accepted risk (owner decision). The target only moves it into the box user's keychain, out of workspaces and the VM. | A box-user compromise can still push to every package the owner can write. F7/M12 decides whether such an image can reach production. |
| F7 declarations without a signature check | No. Signing per repository does nothing for a `releaseId`-only declaration. | M12. Per-repository keys make M12 more urgent: the per-watch key only matters where admission runs. |
| F5 one Mac, every credential | Partly. Credentials are split between two users, and no VM holds any. | Still one machine. Its loss loses every age identity unless they are backed up (M10). |

**Residual threats of the target itself:**

- **Compromised host (the box user).** Whoever runs as `_kiln` holds every
  repository's age identity, the App key and ghcr push. Per-repository keys
  limit the damage from *one* leaked item, not from a host compromise. Two
  mitigations: an age identity that can't be exported (a Secure Enclave age
  plugin **[unverified for this setup]**), so an attacker can sign only while
  present; and one box user per repository if the blast radius has to shrink
  further. The owner's admin account can `sudo` into `_kiln`, so a compromised
  owner session with sudo is a box compromise. Require a password for sudo, and
  don't cache it.
- **Digest substitution between VM and host.** This is closed by control 4:
  the host signs only what it hashed and pushed. It reopens if kiln ever accepts
  a digest or a registry push from the VM. That needs a test that a VM-reported
  digest is ignored.
- **A malicious build input in a trusted build.** This remains, as it does
  for any builder. A compromised dependency in a push build still produces a
  validly signed, malicious image. What the target changes is that it can no
  longer steal the key, persist into the next run, or reach production
  directly. Pinned dependencies, review, and provenance that lists the inputs
  are the remaining controls.
- **The VM definition as an attack surface.** If `.kiln/vm.yaml` comes from
  the commit without the allowlist (control 1), one line (`mounts: [{location:
  "~"}]`) returns the box user's home to the PR.
- **The base image as a supply-chain item.** It is signed by the image
  repository's key. That key needs the same SOPS + age handling, and its own
  watch-like verification policy in kiln.
- **Hypervisor escape.** This is out of scope to mitigate. The likelihood is
  low, and it is why the VM still holds nothing.
- **Rotation without overlap.** See §6.2. Until RollOps accepts a key list per
  watch, every rotation is a short release outage for that repository.

### 6.5 Migration order

Each step is safe on its own and leaves the chain working.

| Step | What | Closes | Depends on |
|---|---|---|---|
| 0 | **Now, minutes:** switch `current-context` away from production, `chmod 600` the agent kubeconfig, and confirm and delete the stale copies (M2, first part). Bind `warden/gate` to the kl-kiln-ci App (M5). | F1 (accidental use), F3 (spoofed status) | — |
| 1 | Release kiln with #149–#158 and upgrade all 8 boxes (M4). | F4 | Kiln release |
| 2 | Create the `_kiln` user and move the boxes, App key, the ghcr push login (M11: the owner's, accepted risk) and build secrets into it, with no kubeconfig. Boxes still sign with the fleet key, through a **file** reference for this step instead of `k8s://`. | F1 for builds | 1 |
| 3 | Give the agents a non-admin cluster identity, keep the owner's admin certificate off disk, and rotate the k3s client CA (M2, second part). | F1 for sessions | Maintenance window |
| 4 | **RollOps:** per-watch key lists (ADR-0013 amendment) and the deploy-time gate that honours per-watch keys. | Rotation overlap, F3 (gate off) | — |
| 5 | **Kiln:** `sops+age` key reference, read from the watched-branch checkout, decrypted in-process, keychain ACL to the kiln binary. Then, per repository: generate a key, commit `.kiln/cosign.key.enc`, mount the public key on its watch, and switch. | F2 (key half) | 2, 4 |
| 5b | Move first-party `releaseId`-only declarations to `release:` declarations (M12). | F7 | 4 |
| 6 | Stop trusting the fleet key: remove `ROLLOPS_COSIGN_KEY`, and delete `signing/cosign-key` (an owner step; it can't be undone). Turn `ROLLOPS_ARTIFACT_GATE` back on. Set the source gates (M6). | F1/F2 fully, F3 | 5 for every watch |
| 7 | **Kiln:** the Lima executor with controls 1–5, a signed base-image repository, and multi-arch images. Run PR gates in the VM first, then push builds. | Residual B2 classes; the "malicious input steals keys" path | 2 |
| 8 | Shrink rollopsd's ClusterRole and add PSA labels (M7). Narrow the third-party Apps (M9). Write and test the restore runbook, including the age identity backup (M10). | F2 (power half), L1, F5 | — |

Steps 0, 1 and 3 need no new code. Steps 4, 5 and 7 need ADRs: RollOps for 4,
kiln for 5 and 7.

## 7. What was not verified

- That a build step **actually** reads `~/.kube/config` during a live box run.
  It follows from same uid and no sandbox, and kiln reproduced the hook path
  (kiln B2-E1), but no exploit was run against a live box.
- Where warden keeps its private key (L5, C8).
- Whether the Docker Desktop credential helper prompts when another process
  asks (C6), and the scope of `NODE_AUTH_TOKEN` (C7).
- Whether k3s API audit logging is on, which decides whether a direct
  `kubectl` change by C1 leaves any trace.
- Whether netrun marks agent-authored commits (B1 repudiation).
- The GitHub App installations and protection on the `Nox-HQ` organization,
  which one box (`nox-intelligence`) builds from.
- Org-level rulesets: the API needs `admin:org`, which the token lacks.

## 8. Keeping this true

Re-read this model when any of these changes: a box plist, a kubeconfig on
the Mac, branch protection or org rulesets, an App's permissions or
installation scope, the rollopsd ClusterRole or admission settings, or the kiln
version on the boxes. Record the commits it was read against at the top. A
change that adds a credential adds a row to §3. A change that adds an edge
from the build side to the cluster is a breach of the principle, and it needs
an ADR, not a row.

## References

- Kiln: [threat model](https://github.com/klarlabs-studio/kiln/blob/main/docs/threat-model.md),
  [isolation](https://github.com/klarlabs-studio/kiln/blob/main/docs/isolation.md),
  [RollOps handoff ADR 0002](https://github.com/klarlabs-studio/kiln/blob/main/docs/adr/0002-kiln-rollops-handoff.md)
- RollOps: [ADR-0004](../adr/0004-rollops-stores-artifact-references-not-artifacts.md),
  [ADR-0010](../adr/0010-git-declares-the-release-and-verification-admits-it.md),
  [ADR-0012](../adr/0012-git-declares-the-workload-a-release-deploys-into.md),
  [ADR-0013](../adr/0013-a-watch-can-trust-its-own-signing-key.md),
  [image automation](../image-automation.md),
  [RBAC](../security-rbac.md), [git auth](../git-auth.md),
  [agent operator](../agent-operator.md), spec §40 invariants in
  [rollops-next](../architecture/rollops-next.md)
