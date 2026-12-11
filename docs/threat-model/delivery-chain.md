# Threat model: the delivery chain

- **Status:** v1, 2026-12-11, read against rollops `main` at `68166ec`, kiln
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
| C6 | ghcr push credentials | Docker Desktop credential store (`credsStore: desktop`) | Same uid **[unverified: whether the helper prompts]** | Push any tag to the org's packages |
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

## 5. Mitigations, ranked

Each mitigation names the finding it closes and whether it needs an **owner
decision** (a trade-off only the owner can make) or is **mechanical** (do it).
None of these was applied while writing this document.

| # | Mitigation | Closes | Effort | Owner decision |
|---|---|---|---|---|
| **M1** | **Take the signing key out of the cluster.** Choose one: (a) a cloud KMS key (`awskms://` or `gcpkms://`) that only the boxes' signing identity can *use*, never export; (b) keyless signing with the App's OIDC identity, with `ROLLOPS_COSIGN_IDENTITY` and `ROLLOPS_COSIGN_ISSUER` on the RollOps side; (c) a local key file in a separate box user's home (M3). Then set `KILN_COSIGN_KEY` to it in all 8 plists, rotate the fleet key (the cluster copy must be treated as exposed), and delete `signing/cosign-key`. | F1 (signing half), F2 (key half) | M | **Yes: KMS (new dependency and cost) vs keyless (Rekor public log; kiln ADR 0001 trust root) vs a local file (cheapest; only as safe as M3).** Recommendation: (a) KMS. It is the only option where a box compromise cannot copy the key. |
| **M2** | **Remove production credentials from the build and session side.** Change `current-context` away from production. Delete the old and backup copies once the owner has confirmed they aren't needed, and `chmod 600` the agent kubeconfig now. Then issue a **non-`system:masters`** client identity per use: an `agent-readonly` identity (`get`, `list`, `watch`, no Secrets) for kubectl-mcp, and the owner's admin cert kept off-disk (in a password manager, loaded when needed). Rotate the k3s client CA so the old certificate stops working. | F1 | M | **Yes: whether agents get any write access to the cluster at all.** Recommendation: none. Agents change production through RollOps (INV-004), which [`docs/rbac-agent-deploy.yaml`](../rbac-agent-deploy.yaml) and [`docs/agent-operator.md`](../agent-operator.md) already describe. Rotating the CA means a maintenance window. |
| **M3** | **A separate macOS user for the boxes** (`_kiln`, standard and non-admin), with its own `HOME`, its own App key, ghcr token and keychain, and no kubeconfig at all. launchd `UserName` in the plists, or LaunchDaemons. Agents and the owner's shell can then no longer read box credentials, and box builds can no longer read the owner's. | F1, F5 | M | **Yes: accept the operational cost** of a second account (file ownership, Docker Desktop access for that user **[unverified feasibility]**). It doesn't replace M1 and M2. It limits what one compromised build reaches. |
| **M4** | **Upgrade boxes to a kiln release that contains #149–#158.** Cut v0.14.0 from kiln `main`, then upgrade the Homebrew binary that all 8 plists call. | F4 | S | Mechanical once kiln is released. **Decision: whether to release before or after the remaining kiln issues** (mnemos records "threat-model findings are fixed before Kiln's own release is on hold"). |
| **M5** | **Bind the required check to its producer.** Set `app_id` of `warden/gate` to the kl-kiln-ci App on every box repository. Turn on `enforce_admins`. Re-enable armada's ruleset. Better, move all of it into one org ruleset so a new repository can't miss it. | F3 | S | **Yes: `enforce_admins` blocks the owner's own emergency merges.** Recommendation: enable it, and use a documented ruleset bypass for break-glass. |
| **M6** | **Make RollOps verify the gate's evidence.** Set `ROLLOPS_SOURCE_GATES` and `ROLLOPS_SOURCE_KEYS` so admission requires the carried warden VSA (kiln B5-S2). Pin the source repository and ref once kiln #154 is released (kiln B5-E1). Re-enable the deploy-time artifact gate once the per-watch key is honoured there too (the ADR-0013 follow-up that `docs/image-automation.md:77` calls for). | F3, F4 | M | **Yes: the artifact gate can refuse third-party images.** That needs an allowlist decision. |
| **M7** | **Shrink rollopsd's ClusterRole.** Replace cluster-wide `create pods` and `patch namespaces` with namespace-scoped Roles for the namespaces it manages. Label `kube-system`, `signing` and `rollops-system` `pod-security.kubernetes.io/enforce=restricted` (or `baseline` where a workload needs it). Add a Kyverno or ValidatingAdmissionPolicy that refuses rollopsd-created pods that mount Secrets outside their namespace. | F2 | M | **Yes: per-namespace RBAC means onboarding a namespace is a manual grant.** That is the trade-off ADR-0012 would need to record. |
| **M8** | **Rotate or remove the orphan `~/.config/kiln/cosign.key`.** Find out what it signs, and delete it if nothing does. | F5 | XS | Yes, because deleting a key the owner may still need can't be undone. |
| **M9** | **Narrow third-party Apps** (L1) to the repositories they are used on, and drop `workflows: write` where it isn't needed. | L1 | S | Yes: which repositories each assistant needs. |
| **M10** | **Write the box restore runbook** (new Mac: user, plists, App key, signing identity) and test it once. Consider a second build host later, but not before M1–M3. Otherwise the credentials only spread further. | F5 | S | No |

**Order.** M2's first step (change `current-context`, delete the backups,
`chmod 600`) costs minutes and closes the widest door. Do it first. Then M1
and M5 together: the key rotation and the bound gate are independent of each
other. Then M4, M3, M7, M6.

## 6. What was not verified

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

## 7. Keeping this true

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
