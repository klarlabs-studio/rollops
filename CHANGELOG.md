# Changelog

## Unreleased

## v1.8.0 - A release in Git can name its backup step; the store is copied before it changes

Released 2027-01-01.

Upgrade notes:

- **Nobody has to change a setting, and the store is not migrated** (it stays
  at schema 36). Going back to v1.7.1 is possible as it is, as long as no
  watched declaration names a database hook and no release with one was
  declared from Git.
- **Upgrade rollopsd before the first declaration names a hook:** v1.7.1
  refuses a declaration with `release.database`.
- **Free space before a later update that migrates the store:** the data
  volume needs at least twice the size of the store and its `-wal` file free,
  or rollopsd stops before migrating and says so (#444).
- **`rollops version` and `rollops doctor` ask GitHub for the latest release,**
  at most once a day and only in a terminal outside CI. Turn it off with
  `updateCheck: false` or `ROLLOPS_UPDATE_CHECK=off`.

Added:

- **A release declared in Git can name reviewed database hooks** (#394,
  ADR-0014), for example a backup before every rollout. Git names the hook,
  the operator keeps the command in `ROLLOPS_DATABASE_HOOKS`.
  `ROLLOPS_DATABASE_HOOKS_REQUIRED` requires a hook and its timing for a
  target, so a change in Git alone cannot drop it. Plans show when a release
  drops a hook. Image automation waits for a person when the current release
  says it is backward compatible. Changing only the hook needs a new version.
- **`rollops version` and `rollops doctor` say when a newer stable release is
  out** (#442). The answer is kept in a local file, and nothing is installed.
- **rollopsd copies the store before a schema migration** (#444). The copy
  is written with the code of `rollopsd backup`, checked, and named with a
  running number, the schema it holds and the schema the upgrade goes to;
  only then does the migration run. It lies beside the store, or in
  `ROLLOPS_MIGRATION_BACKUP_DIR`, with mode `0600`. Three are kept: the
  oldest copy of the upgrade under way and the two newest. If the copy
  cannot be written, nothing is migrated and the start stops.
  `ROLLOPS_MIGRATION_BACKUP=off` migrates without a copy on purpose. The
  `rollops` CLI does the same when it opens a store in-process. See
  docs/sqlite-backup.md for the way back.

Fixed:

- Image automation waits when an inline update would change reviewed database
  hooks, reuse a registered version, or miss a target's required hook. Updates
  by release ID use the registered release's hooks and flag any hook change
  in the commit or pull request title.

## v1.7.1 - rollopsd starts only when asked to

Released 2026-12-28.

Upgrade notes:

- **Only `rollopsd` without arguments starts the server.** `help`, `-h`
  and `--help` print the usage and exit 0. Any other argument besides
  `version` and `backup` prints the usage to stderr and exits 2, and so
  does `version` with extra words. A script or unit that started rollopsd
  with an extra argument, which was ignored before, now stops at once:
  remove the argument.
- **No store migration.** Going back to v1.7.0 is possible as it is.

Fixed:

- **`rollopsd --help` or a mistyped argument no longer starts a second
  server** (#446). Only `rollopsd` without arguments starts the server.
  `help`, `-h` and `--help` print the usage and exit 0; any other unknown
  argument prints it to stderr and exits 2. Nothing is opened or cloned
  for them. The server now binds its HTTP and gRPC listeners before it
  opens the store or clones a watched repository, so a second server
  beside a running one ends at the taken address and touches nothing.
  `rollopsd version extra` is now refused like any unknown argument.

## v1.7.0 - A target can leave RollOps' management; concurrent writes wait their turn

Released 2026-12-27.

Upgrade notes:

- **The store is migrated once (schema 36), so take a backup first.**
  rollopsd rewrites the text of every rollout's times in a fixed-width form
  when it first opens the store; the times themselves stay the same (#438).
  On a test store with 5,000 rollouts this added about 0.1 s to startup.
  rollopsd makes no backup by itself: run `rollopsd backup <destination>`
  with the running version before the upgrade. A row whose time cannot be
  parsed is left as it is and counted in one line on stderr.
- **Going back to v1.6.0 is possible.** It opens and reads the migrated
  store, lists rollouts in the right order, and its backups work. Rollouts
  it changes keep its older text form, so for them alone the order within
  one second can be wrong again, as in v1.6.0. Restoring the backup taken
  before the upgrade is the other way back.
- **A write may now wait up to 5 seconds instead of failing.** When two
  writers meet, the second waits for the first, up to the busy timeout,
  instead of failing at once with `database is locked` (#440). A client that
  retried on that error sees it only when the wait runs out.
- **A store with a relinquished target, read by v1.6.0, shows it as
  retired.** v1.6.0 refuses deployments there and leaves it out of drift,
  and answers the relinquishment RPCs with `Unimplemented` (#417).

Added:

- **A hook confirmation can name the run it confirms** (#430).
  `DATABASE_HOOK_RUNNING` names the open run. Promote, rollback and apply
  take `database_hook_run_id` with `confirm_database_hook_ended` (CLI:
  `--database-hook-ended=<run id>`). If the open run is another one, the
  request is refused with the new code `DATABASE_HOOK_RUN_CHANGED` and
  nothing is recorded. Without a run id, a confirmation works as before. The
  run id is part of what an idempotency key stands for, and the audit names
  the run.
- **Relinquish a target without deleting it** (#417, ADR-0009 amendment). A
  person ends RollOps' management of a target and leaves what runs there as
  it is: `rollops relinquish plan <deployment-id>`, a different person's
  approval, then `rollops relinquish apply <plan-id> --plan-hash <hash>`. The
  API has `CreateRelinquishmentPlan` and `ExecuteRelinquishment` (HTTP
  `:plan-relinquishment` and `:relinquish`); MCP has `plan_relinquishment` and
  `execute_relinquishment`; the dashboard offers **Plan relinquishment** on a
  promoted deployment. It needs `rollouts.retire` and writes nothing to the
  target. The target is fenced at once: deployments are refused, and drift
  and the unobserved gauge leave it out. Governance sees the action
  `relinquish`; a policy that forbids `retire` does not forbid it. A
  relinquishment never takes over a retirement that has started. A reviewed
  reactivation takes the target back, starting from its live state. The
  retirement receipt now carries `ending` (`retire` or `relinquish`), and a
  fenced target's refusal says which fence holds it. An older rollopsd
  answers the new RPCs with `Unimplemented`.

Changed:

- **The release notes are the tag's CHANGELOG section** (#432). The release
  run publishes the section, with its upgrade notes, instead of a generated
  commit list, and stops before publishing anything if the CHANGELOG has no
  section for the tag.
- **The release image builds faster.** Its build stage now runs on the build
  platform and cross-compiles `rollopsd` for each target platform, instead of
  compiling the linux/arm64 binary under emulation. The binary is built with
  the same flags, the same version stamp and CGO off, as before; the runtime
  stage, its checksum-verified tools, the signature, the provenance and the
  SBOMs are unchanged.
- **One command verifies a published release:** `scripts/verify-release.sh
  <tag>`, read-only. It checks the image's signature and provenance, the
  signed checksums of the binaries, the SBOMs, and that the release notes are
  the tag's CHANGELOG section. A negative check passes only when cosign
  refuses for the reason the check is about; any other error fails as "could
  not be judged". The downloaded binary runs only after its checksums and
  their signature passed. It exits non-zero when any check fails. The release
  checklist runs it before a pin.

Fixed:

- **Concurrent writes wait instead of failing with "database is locked"**
  (#440). A store transaction that read before it wrote could fail at once
  when another connection, in rollopsd or the in-process CLI beside it,
  wrote in between. Write transactions now take the write lock when they
  begin and wait for the other writer, up to the busy timeout.
- **The rollout lists are newest first, also within one second** (#438).
  Rollout times were sorted as trimmed text, so when two rollouts of one
  target changed within the same second, the older one could be taken as
  the target's current rollout by drift, the fleet view, the prior manifest
  and rolling back the latest rollout. Times are now stored as fixed-width
  UTC. A migration rewrites the text of existing rows once; the times
  themselves stay the same. Rollouts that an older version changes after this
  one migrated the store keep the old text, so for them alone the
  misorder within one second remains possible, as in v1.6.0.

## v1.6.0 - A database hook runs once and keeps its target; every release carries SBOMs

Released 2026-12-27.

Upgrade notes:

- **A deployment can now be refused with `DATABASE_HOOK_RUNNING`.** If a
  reviewed database hook was interrupted, or stopped at its timeout, Rollops
  refuses new deployments on its target, and does not run the hook again,
  until the hook's timeout plus one lease period has passed. The error says
  until when. For a hook interrupted under v1.5.0, which recorded no start
  time, that is 30 minutes plus one lease period from the deployment's last
  change before the upgrade, and the error says that no start time was
  recorded. A person or CI who knows the hook has ended can confirm it, with
  a reason: on the apply of the next deployment (`rollops deploy …
  --detail "…" --database-hook-ended=true`), which is the way when the
  interrupted deployment has failed, or on the promote or rollback of the
  deployment whose hook it is (`--reason "…" --database-hook-ended=true`).
  An agent cannot confirm. The next deployment still runs its own hooks, so
  a hook command must recognise a change that the interrupted run may
  already have made. Clients that treated every refusal of a busy target as
  `CONFLICT` see this new code for this case.
- **Smoke commands and database hooks no longer leave processes behind.**
  When one ends, or is stopped, every process it started is killed. A
  smoke command that started a background process and expected it to keep
  running needs to start that process another way.
- **No store migration.** Going back to v1.5.0 is possible: it ignores the
  new run records and runs an interrupted hook again at once, as it did
  before.

Added:

- **Every release carries SBOMs** (#414). Each archive has a CycloneDX SBOM
  beside it (`<archive>.sbom.json`), named in `checksums.txt`, so the
  manifest's one signature covers it too. Each platform image of rollopsd
  (linux/amd64, linux/arm64) carries a signed CycloneDX attestation on its
  own digest, signed by the release workflow's identity for the tag. The
  release run verifies both before it moves `:latest`. The commands to check
  them yourself are in `docs/release-checklist.md`.

Changed:

- **A reviewed database hook that may still be running is not started again**
  (#423). A hook that did not end by itself (stopped at its timeout or by a
  cancelled caller, or whose Rollops process stopped or lost the target) may
  still be at work in the database. Rollops waits for the hook's timeout plus
  one lease period before running it again, and refuses a new deployment on
  that target until then, with `DATABASE_HOOK_RUNNING` saying until when. A
  person or CI who knows the run has ended confirms it with the promote or
  rollback request (`confirm_database_hook_ended` with a `reason`,
  `--database-hook-ended=true` in the CLI); an agent cannot. A hook that
  ended by itself with an error may run again at once. A post-promote hook
  without a confirmed outcome blocks new deployments on its target until the
  deployment is promoted or rolled back.
- **A stopped hook or smoke command takes its children with it** (#423).
  Database hooks and smoke commands run in their own process group: when one
  is stopped at its timeout or by a cancelled caller, every process it
  started is killed too, and whatever it left running is killed once it
  ends. Before, only the command itself was killed, and a `psql` or
  `pg_dump` started by a hook script could keep running.

Fixed:

- **Reviewed database hooks keep the target while they run** (#422, #423).
  Pre-deploy, post-promote and reverse hooks may run up to 30 minutes; the
  target lease is now renewed while they run. If it is lost anyway, Rollops
  records only the hook's own result, bound to that run, and changes neither
  the deployment's phase nor a newer run's record. A lease that expired, or
  that another Rollops took in the meantime, can no longer be renewed, and
  lease expiry is now compared correctly within the same second.
- **A person can confirm at the next deployment that an interrupted hook
  ended** (#428). When the process stopped during a pre-deploy hook, the
  deployment failed, and promote or rollback, the only requests that could
  confirm the hook's end, refused it: the next deployment waited out the
  whole window. The apply request now takes `confirm_database_hook_ended`
  with `detail` as its reason (`rollops deploy … --detail "…"
  --database-hook-ended=true`), from a person or CI only. The new deployment
  still runs its own hooks. A hook interrupted under v1.5.0, which recorded
  no start time, now counts its window from the deployment's last change
  before recovery, not from the recovery, and the error says so.

## v1.5.0 - A canary checks every step and does not hold forever; the release signs itself

Released 2026-12-26.

Upgrade notes:

- **A canary with declared checks now runs them at every step.** Prometheus
  analysis, HTTP and TCP probes and smoke commands run at the end of each
  step's bake, not only the last. A canary of three steps queries its
  provider and runs its probes three times instead of once; size rate limits
  and command side effects for that. Declarations that were valid in v1.4.0
  stay valid: nothing is refused.
- **An inconclusive canary pause now ends after a time limit, 10 minutes by
  default.** While it holds, the daemon measures again at the step's
  interval: a pass resumes the same step with a fresh bake, a failure fails
  at once. A hold on target health now resumes on its own once health is
  back; it used to wait for `resume`. If the checks stay unreadable and
  nobody resumes, the deployment
  fails with cause `canary-unclear`, and a reviewed automatic rollback
  restores the previous release. Set a target's limit with
  `canaryInconclusiveTimeout` (1 minute to 24 hours); it cannot be switched
  off. A pause you set yourself with `pause` never expires. Canaries already
  paused before the upgrade have no deadline and are not ended by it:
  `rollops deployment status` and the dashboard mark them "paused before 1.5,
  no time limit". Check them after the upgrade.
- **One additive store migration.** Target bindings gain a column for the
  canary limit. Going back to v1.4.0 is safe: it ignores the column, and a
  target with a set limit then uses no limit at all.
- **A correction to the v1.4.0 upgrade notes.** They offered retirement for
  every unobserved target. Retirement works only for Deployment, StatefulSet
  and DaemonSet targets. Any other target can leave the unobserved report by
  being watched: declare its release by `releaseId` in a watched repository.

Added:

- **Releases are signed and carry signed provenance** (#381). The rollopsd
  image is signed keyless by the release workflow's identity for the tag, and
  carries a signed SLSA v1 provenance attestation that names the tagged
  commit; `checksums.txt` is signed the same way. The release run verifies
  both before it moves `:latest`, which now happens only after that. The
  commands to check a release yourself are in `docs/release-checklist.md`.
  These are the checks rollopsd applies to the apps it admits; whether
  rollopsd admits its own image is a separate decision.

Changed:

- RollOps no longer depends on `go.klarlabs.de/mnemos`, `go.klarlabs.de/axi`
  or `github.com/felixgeelhaar/decisionkit`. They were pinned by blank
  imports in `internal/stack` and used nowhere. RollOps requires no sibling
  tool, and a test checks `go.mod` for that. Nothing changes at runtime.

Fixed:

- A canary ran its declared checks only at its last step, so a version that
  answered with errors took every earlier step's weight before it failed
  (#399). Only a pass now raises the weight.
- A canary paused on inconclusive checks held its weight and the target
  indefinitely (#400). `rollops deployment status` (field `canary_hold`) and
  the dashboard show why a canary holds and when it will fail; a late
  `resume`, also without a daemon, fails it instead of continuing.
- A canary's checks could outlast the two-minute target lease, so another
  replica could take the target while the first was still deciding (#413).
  The lease is renewed before each check, and a tick that lost it stops
  without acting.

## v1.4.0 - Drift shows what the watch checked, and failures stay visible

Upgrade notes:

- **Upgrade in this order, so nobody is paged by surprise.**
  1. Move the image to this release and wait for the watch to poll at least
     once (60 seconds by default).
  2. Before the alerts exist, look at the three new gauges.
     `rollops_target_failing` and `rollops_image_automation_failing` name
     each watched target and image declaration whose last attempt failed;
     fix or explain each one. `rollops_target_unobserved` (or
     `rollops target-drift`, column `observation`): every target it lists
     has a settled rollout that no watch checks: a one-shot deploy, or a
     target whose watch was removed. For each one, either **watch it**
     (declare its release in a watched repository) or **retire it** (plan
     and execute a workload retirement; a completed retirement leaves the
     report and the alert). There is no way to silence a target that keeps
     running without a watch: nothing confirms its live state, and that is
     worth an alert.
  3. Then re-apply `deploy/kubernetes/rollopsd-monitoring.yaml` for the new
     alerts below. Without it the metrics are exposed but nothing alerts on
     them.

  No flag, environment variable or configuration field is added.
- **One additive store migration.** The daemon adds a table for the watch's
  drift checks. Going back to v1.3.0 is safe: it opens the database and
  leaves the table unread.

- **v1 targets are no longer shown as drifted after a release when nothing
  is wrong** (#353). Until now the drift report, the dashboard and the API
  compared a fingerprint taken before the deploy, so a v1 target could read
  drifted after its release while the watch found it in sync. They now show
  the result of the watch's own check, the one that records the drift
  events, including a payload difference behind a matching fingerprint. A
  check from before the rollout settled is not counted, and a settled target
  without a recent check is `awaiting_observation`, then `unobserved`, never
  in sync. Targets taken down by a completed workload retirement are left
  out. The daemon stores the checks in a new table; going back to v1.3.0
  leaves it unread and in place.
- **An unobserved target raises an alert** (#353).
  `rollops_target_unobserved{target}` is 1 for each target that is still
  unobserved, and `RollopsTargetUnobserved` names it after another 15
  minutes. Watch the target or retire it; see the upgrade order above.
- **The drift report no longer slows down as history grows** (#353). It runs
  on every watch poll and every dashboard load, and read every rollout and
  the whole history table each time. It now reads the latest rollout of each
  target and only that target's current phase: with 100,000 history rows,
  306 ms and 108 MB per report became 18 ms and 196 KB.
- **A failure that lasts is said again hourly** (#397). An identical failure
  stays quiet after its escalation (#182), but every hour the log names the
  target, the error and how long it has failed, for reconciles and for image
  automation. Before, an expired registry credential was named ten times and
  then never again, and the lines rotated out of the log.
- **The metrics name what fails** (#397). `rollops_target_failing{target}` is
  1 while a watched target's last reconcile failed, and
  `rollops_image_automation_failing{declaration}` does the same for image
  automation, which had no metric before. Both are bounded by the watch list.
  A replica that loses the reconcile lease drops both, so only the leader
  reports what fails.
- **Alerts name the failing target** (#397). `RollopsTargetFailing` and
  `RollopsImageAutomationFailing` fire per target or declaration after 15
  minutes. Re-apply `deploy/kubernetes/rollopsd-monitoring.yaml` to get them.
- **A registry that refuses access is reported as that** (#397), not as
  "signature does not verify": nothing was verified. The declared release is
  still refused, now with "the registry refused access" and the hint that its
  credential may have expired or lack pull access.
- **The UI session cookie is marked `Secure`.** Browsers send it only over
  HTTPS (Chrome, Firefox and Safari 27 or later also on `http://localhost`),
  so the session token that stands in for the UI password never travels in
  plain text. Reach the dashboard over HTTPS (its own TLS or a
  TLS-terminating proxy). Where the browser does not keep the cookie, such as
  plain HTTP on another host name or older Safari on localhost, each request
  authenticates with the basic-auth credentials again.
- **Basic-auth clients no longer pile up UI sessions.** A client that never
  returns the session cookie (curl, a script, such a browser) got a new
  in-memory session on every request, and one never presented again was never
  removed, so memory grew for as long as the daemon ran. A basic-auth login
  now gets the operator's running session while it is valid; at most one
  lives at a time.
- **`make integration` takes its containers down however it ends** (#378).
  Before, every run that reached the tests left its five servers running,
  ports and well-known credentials included, and a failed teardown was
  hidden. Each run now has a compose project of its own (`rollops-it-<pid>`)
  and removes only that project, after a pass, a failure, a failed setup, or
  Ctrl-C/SIGTERM, which also stops the running tests. A failed teardown fails
  the run and says how to remove what is left. The dev Vault's root token
  is drawn at random for each run instead of a fixed one written into the
  harness.
- **The root `rollops.yaml` is gone** (#404). It was a v0 RolloutConfig that
  no v1 daemon reads, pinned to v0.34.15, and it read as the way rollopsd keeps
  itself current. rollopsd is pinned in
  `deploy/kubernetes/rollopsd-deployment.yaml`, one reviewed change per
  release, and Dependabot no longer proposes bumps for a file nobody reads.

## v1.3.0 - Current kubectl, and rollopsd gets time to start

Upgrade notes:

- **The image drives API servers 1.36 to 1.38.** It now carries kubectl 1.37;
  kubectl works one minor version either side of the API server. v1.2.x
  carried kubectl 1.31 (1.30 to 1.32). Check your cluster's version before
  moving the image; for another version, build it with the three `KUBECTL_*`
  build arguments (docs/deploy-kubernetes.md). The systemd install uses the
  host's kubectl and is unchanged.
- **Kustomize moves from v5.4 to v5.8** (embedded in kubectl). Every
  kustomization we could render produced byte-identical output on both, with
  one exception: a kustomization containing a `PodSecurityPolicy`
  (`policy/v1beta1`, removed from Kubernetes in 1.25) now fails with
  `visit traversal on path: [image reference]`. Remove the PodSecurityPolicy.
  Deprecated fields (`commonLabels`, `patchesStrategicMerge`, `vars`, …) still
  build and still only warn.
- **Re-apply `deploy/kubernetes/rollopsd-deployment.yaml`** for the startup
  probe below. Nothing else in it changes apart from the image, and no flag,
  environment variable or configuration field is added.
- **The licence is Apache-2.0** from this release on (below).

- **Updated bundled tools.** The rollopsd image carries kubectl v1.37.4 and
  cosign v3.1.7, each pinned to its published sha256, and enforces Alpine
  3.25's busybox. A test fails when the image's apk floors were not checked
  against the Alpine branch it builds on, so a base bump can no longer leave
  them behind.
- **A startup probe holds liveness off until rollopsd listens** (#380).
  rollopsd listens only after its store's integrity check and a clone of every
  watched repository; both grow, and a start of 51 seconds was killed by the
  liveness probe mid-clone. The startup probe waits up to 5 minutes; after
  that a start is restarted as before.
- **Built with Go 1.27.5 and golang.org/x/net v0.64.0** (#382), on Alpine 3.25
  (#355). `release.yml` reads the Go version from `go.mod` like every other
  workflow.
- **Least-privilege cluster access for the build side** (#384, #386).
  `deploy/rbac/least-privilege/` holds a read-only `workload-observer` role, its
  per-namespace binding, and a `kiln-signer` account that can read one signing
  key; `docs/runbooks/kiln-cluster-access.md` issues the kubeconfigs. Applying
  them is optional and separate from rollopsd.
- **A threat model of the whole delivery chain** (#383, #391), from session to
  production, in `docs/threat-model/delivery-chain.md`.
- **The licence is now Apache-2.0 instead of MIT.** You may still use, change and
  sell it freely; new are an explicit patent grant and that changed files must
  say so. Releases published under MIT keep that licence.
- CI: the provenance linter matches CI's (#388); the weekly dependency job is
  pinned to a commit and receives only the token it needs (#392).

## v1.2.3 - A proposal can wait for a person to merge it

Upgrade notes:

- Set `imagePolicy.merge` in a declaration only after rollopsd runs this
  release. Earlier daemons refuse a declaration that sets `merge` (fail
  closed).
- Without `merge`, nothing changes: `auto` is the default, and proposals arm
  GitHub auto-merge exactly as in v1.2.2. No flag, environment variable or
  watch-configuration field is added.

- **A pull request proposal can wait for a person to merge it** (#369, #375).
  `imagePolicy.merge: manual` on a v1 declaration means Rollops never turns on
  GitHub auto-merge for its proposals, and turns it off on one opened earlier
  under `auto`. Merging the proposal is then the deploy approval. `auto`, the
  default, keeps today's behaviour: the proposal merges itself once its required
  checks pass. `merge` is refused with `writeback: push` and for any other value.
  Daemons before this release refuse a declaration that sets `merge`. A
  proposal found with auto-merge armed (opened under `auto`) is disarmed; if
  disarming fails, the error is reported rather than leaving it to merge itself.
- **`make integration` runs from a fresh checkout** (#376). `run.sh` creates
  the gitignored `test/integration/keys` directory before `ssh-keygen` writes
  into it.

## v1.2.2 - A watch's own signing key; init containers move with their release

Upgrade notes:

- Add `admissionKeyFile` to a watch only after this release runs. Earlier
  daemons ignore the field and verify with `ROLLOPS_COSIGN_KEY`, so they refuse
  that watch's declarations (fail closed).
- Rendering changes only for a workload that names its container and runs
  another container or init container from the same repository. Such a
  container now takes the release image. vorhut's workloads render
  byte-identical.

- **A watch can trust its own signing key** (ADR-0013). A watch entry's
  `admissionKeyFile` names a mounted public key. That watch's declared releases,
  and image automation's candidates for them, are verified with that key
  alone, instead of `ROLLOPS_COSIGN_KEY`. The builder policy, the commit join and
  the source gate are unchanged. Other watches keep the fleet admission. The key
  is checked when the watch configuration loads, and a private key is refused. A
  declaration cannot carry a key. This lets kraftsport-coach, which signs with
  its own release key, declare OCI image releases.
- **A release moves every container on its repository, not only the named
  one** (ADR-0012 amendment). With `workload.container`, the release image
  replaced that container only, so a `migrate` init container running the app's
  own image stayed on the old release and the new release's migrations never
  ran. Every container and init container on the named container's repository
  now takes the release image, and need not be pinned in Git. Images on other
  repositories, such as a busybox init container, are unchanged and must still
  be pinned.
- **Image automation says each declaration's result once, not every poll.**
  A declaration that could not advance logged the same line on every poll;
  vorhut's seven services logged about 29,000 in three days. Per declaration,
  a failure is now named once, escalated once after 10 identical polls, and
  then held quiet until it changes or clears. A steady status such as
  `awaiting-release` is logged when it changes, `bumped` and `proposed` every
  time. Each line names the declaration file, not only the watch.
- **Image automation on a non-image release says what to change.** `imagePolicy`
  on a release that deploys a manifest bundle (as the v1 cutover registered)
  can never advance. The refusal now names the release and its artifact kind
  and says to declare the running image as the release (ADR-0010) or remove
  `imagePolicy`. It wraps `deploy.ErrImageReleaseRequired`.
- **The integration harness touches only the cluster you name.** Its
  Kubernetes and dogfood tests used kubectl's current context, which could be a
  production cluster. They now run only against `ROLLOPS_IT_KUBE_CONTEXT`, pass
  `--context` on every kubectl call, skip when it is unset, and refuse to adopt
  a namespace that already exists. A unit test keeps every kubectl call in the
  harness behind the named context. The sshd wait offers only the test key
  (`IdentitiesOnly=yes`), so a loaded ssh agent no longer exhausts the server's
  authentication attempts.

## v1.2.1 - Batch watches declare workloads too

- **A catalog batch projects each entry's workload.** v1.2.0 projected a
  declared `workload` only for a watch with a single declaration. A
  `catalogBatch` watch, such as vorhut's, accepted the field and ignored it,
  so its image releases still failed with `the binding has no inline
  "manifest"`. Each batch entry now declares its workload before its release
  is resolved, as a single declaration does. A refused workload fails the
  batch before any target is touched.

## v1.2.0 - Git declares the workload a release deploys into

- **A declaration names the Deployment its image release deploys into**
  (ADR-0012). `DesiredRelease` takes an optional
  `workload: {manifest, container}`. `manifest` is a repository-relative YAML
  file read from the same commit. rollopsd takes the Deployment that matches the
  binding's namespace and resource, checks it, and stores it on the binding
  with the commit it came from. It appends `environment.binding.declared`. The
  same `catalog.declare` grant admits it, and no admin step is needed. An
  unchanged workload writes nothing.
- **An image release can replace one named container.** With `container` set,
  init containers and sidecars pass through untouched. They must be pinned by
  digest, and the credential rules cover every container. Without it, the
  single-container rule is unchanged.
- **Bundle releases ignore a declared workload**, so an app on its cutover
  bundle release can declare its workload ahead of its first image release.
- **Upgrade order:** rollopsd v1.1.2 and earlier reject `workload`. Run v1.2.0
  before any repository declares one. Rolling back fails closed: apps that
  declared a workload stop planning and keep running what they run.

### Plans name a missing inline manifest

- **A declared image release over a binding without an inline manifest says
  so.** v1.1.2 refused such a plan with `expected one Deployment as valid
  YAML`, which read as malformed YAML when the binding had no `manifest` at
  all, as a binding for a manifest bundle has only `ref`, `namespace` and
  `resource`. An OCI image release needs the reviewed Deployment to put its
  image in, so the plan is still refused, now with `the binding has no inline
  "manifest"`.
- **Inline manifest decode errors carry the decoder's detail.** The line and
  the YAML types are included; values the decoder would quote are dropped, so
  a credential in a malformed manifest cannot reach a log (INV-012).

## v1.1.2 - Declared releases deploy to adopted Deployments

- **Declared releases deploy to the Deployments adopted at the v1 cutover.**
  v1.1.1 admitted a declared OCI release but refused to plan it with
  `unsupported existing-engine plan: expected an inline, single-container
  Deployment matching the binding`. The inline manifest check accepted only
  names, labels, ports and the image, so any real Deployment failed: one with
  environment, probes, resources, security contexts, pull secrets, affinity or
  volumes. The check now enforces only what the image replacement needs:
  one `apps/v1` Deployment matching the binding, with one named container and
  no init containers. Every other field is applied as written, and the
  release digest replaces only the container image. The refusal now says
  which rule failed.
- **Creating an environment checks its inline manifest.** A Kubernetes binding
  whose inline manifest the planner would refuse is now refused when the
  environment is created, not on every reconcile afterwards. The migration
  preview uses the same check and translates production-shaped Deployments.
- **Literal credentials stay out of stored manifests (INV-012).** A literal
  environment value, label or annotation whose name marks a credential is
  refused; use `valueFrom.secretKeyRef`. The name patterns are listed in
  [the catalog API reference](docs/api-v1.md).

## v1.1.1 - Admission verifies private images under a read-only root

- **Admission works in the reference deployment.** v1.1.0 refused every
  declared release in production, for two reasons. cosign could not create
  `~/.sigstore` on the read-only root filesystem: the manifest now mounts a
  `sigstore` emptyDir there. cosign also had no registry credentials for
  private images: rollopsd now gives it `ROLLOPS_REGISTRY_USER` and
  `ROLLOPS_REGISTRY_TOKEN` for `ROLLOPS_REGISTRY_CREDENTIAL_HOST` only, through
  a private `DOCKER_CONFIG` and never on its command line. The manifest sets
  that host to `ghcr.io`. cosign no longer inherits the daemon's `ROLLOPS_*`
  settings. A new CI job runs admission inside the image under the manifest's
  read-only root against a private registry.

## v1.1.0 - Git declares the release, and verification admits it

- **Git declares the release, and verification admits it.** A
  `DesiredRelease` can carry its release content: version, source commit, and
  digest-pinned OCI artifacts. rollopsd registers that content in the catalog
  once, when cosign verifies the signature and the SLSA provenance comes from a
  trusted builder and names the declared commit. Unverified images are refused
  and never registered. Image automation proposes digest-pinned declarations
  as pull requests, so a Git merge ships a signed image with no admin step.
  Watches need `catalog.declare` for their target. The rollopsd image now
  includes a pinned `cosign`. See
  [ADR-0010](docs/adr/0010-git-declares-the-release-and-verification-admits-it.md).
  Upgrade rollopsd before you change any declaration, because v1.0.0 rejects
  the new field. `ROLLOPS_ARTIFACT_GATE=off` keeps admission on while turning
  off the fleet-wide deploy-time gate, for fleets that still run images no
  configured builder signs.
- **Upgrade order.** Roll rollopsd out from its reviewed manifest first, with
  `rollopsd-cosign` mounted and the verification settings set. Then grant
  `catalog.declare`: v1.0.x rejects policy files that name it. Only then
  convert declarations. The bootstrap and rollback steps are in ADR-0010.

## v1.0.1 - RollOps branding

- **RollOps branding.** The README includes light and dark logo variants. The
  CLI shows the mark in interactive top-level help.

## v1.0.0 - One v1 release workflow

- **One v1 release workflow.** The CLI, HTTP and gRPC catalog APIs, MCP tools,
  dashboard, and GitOps watcher share the same deployment plans, policy
  decisions, and verification and promotion steps. Kubernetes (including Helm
  bundles), SSH, FTP, and target plugins use the Target v1 contract.
- **Upgrade with the original history intact.** Before upgrading from v0,
  back up SQLite and run `rollops migrate state`. Resolve unfinished rollouts
  and queued schedules on the old binary. Use `rollops migrate config` to
  translate configuration and address any options the preview reports.
  The v1 CLI and daemon refuse to migrate a database with unfinished v0 work.
  Use `rollops target-history` to read retained rollout transitions.
- **GitOps uses explicit environment bindings.** Point watched sources to
  a v1 environment or catalog batch and commit desired releases. Removing a
  watched source stops reconciliation and leaves its Kubernetes resources in
  place. v1 supports reviewed pruning of explicitly identified resources
  through a deployment plan.
- **Plugins declare `target/1`.** Update target plugins before upgrading.
  Reviewed feature flags require a provider that implements atomic revision
  checks and durable replay. The v1 marketplace lists supported versions.
  Built-in Gateway API routing covers v1 canaries and blue-green deployments.
- **Daemon images for Linux amd64 and arm64.** The release image carries the
  matching pinned kubectl binary on each platform. Release candidates use
  their own version tag and leave the stable image tag in place.

## v0.34.15 - Clear reconcile status and recoverable preflight holds

- **SQLite corruption is detected at daemon startup.** Rollops checks
  integrity before running migrations or starting reconciliation. It leaves
  the database available for offline recovery.
- **Image automation logs include the reconcile result.** A Git pin that
  matches the registry can now be reported alongside an apply failure or
  a batch preflight refusal.
- **Watch startup reports how many repositories actually cloned.** Failed
  clones remain eligible for retry, and successful retries are logged.
- **A held preflight refusal can expire.** Reporting a cached refusal no
  longer restarts the retry delay. A config with `spec.continueOnFailure: true`
  is excluded from the repository's batch gate. The default still blocks a
  batch before applying any target if a gating target fails preflight.
- **Security and build updates.** Updated Alpine and Go build dependencies,
  Gorilla WebSocket, OpenTelemetry SDK modules, and `golang.org/x/crypto`.

## v0.34.14 - Failed clones retried, PrometheusRules granted

- **A repo that could not be cloned is retried, not dropped.** A clone failure
  at startup removed the repo from the watch list until the next restart, so
  access granted afterwards (a GitHub App installation, a deploy key) changed
  nothing, and after the first line nothing said the repo was missing. It now
  stays on the list and is cloned again on every tick; a lasting failure is
  logged like any other, escalated after ten identical ticks, then held quiet
  (#229).

- **The daemon's ClusterRole can read and manage PrometheusRules.**
  `rollopsd-infra.yaml` granted `podmonitors` and `servicemonitors` but not
  `prometheusrules`, so re-applying the bootstrap withdrew a grant that had
  been added to the live cluster by hand. A repository that ships a
  PrometheusRule then failed the all-or-nothing preflight and none of its
  targets applied, which fired `RollopsReconcileErrors`. No `delete`, as for
  the other monitoring resources (#230).

## v0.34.13 - Configs outside the repo root, and database hooks that take a dump

- **A config outside the repo root can apply.** The batch preflight rendered a
  config's referenced manifests (kustomize, helm, path) against the checkout
  root, while its reconcile rendered them against the config file's own
  directory. For a config at the root the two agree; for one in `deploy/` no
  relative path satisfied both, so the batch was refused before anything
  applied. Preflight and the dangling-middleware warning now use the config's
  own directory, like the reconcile (#226).
- **A database hook can take a dump, and a repo can ship its network
  policies.** The daemon's ClusterRole may create Jobs (a `pre-deploy`
  `database.migrate` can run `kubectl create job --from=cronjob/...`) and
  manage NetworkPolicies, and Traefik `serverstransports` join `middlewares`.
  Hook commands see `KUBERNETES_SERVICE_HOST`/`PORT` so an in-cluster `kubectl`
  works under the confined environment. The ClusterRole is bootstrap: re-apply
  `rollopsd-infra.yaml` (#225).
- **A stale clone directory no longer wedges a repo.** The watcher cloned straight
  into `<base>/<repo>`, so a directory left by an interrupted run made every
  `git clone` fail with "destination path already exists and is not an empty
  directory", and the repo was skipped until a restart that hit the same leftover
  (#196, defect 3). The clone directory is a cache, so it is now cleared before
  each clone and after a failed one.

## v0.34.12 - Readiness, alerts, and failures that say why

- **`/readyz` checks the store.** It answered 200 unconditionally, so a pod with
  a corrupt database stayed in service while every apply failed for every repo
  (#196, the 2026-09-19 incident). It now runs `PRAGMA quick_check` and a read of
  the rollouts table, and answers 503 with the reason.
- **An unreachable API server is no longer "resource absent".** The Kubernetes
  target turned every `kubectl get` error into an empty live checksum. On
  2026-10-24 the API server refused connections for a moment, every vorhut target
  looked undeployed, and rollops re-applied 14 unchanged manifests, failed, and
  recorded 14 rollbacks. Only a NotFound now counts as absent; any other error
  fails the plan and the next tick retries.
- **A failed rollout records why.** A deploy step that failed without an
  automatic rollback, and a failed scheduled apply, stored the rollout as
  rolled-back with an empty note. The reason reached only the container log,
  which rotates within hours.
- **Metrics are recorded.** `rollops_reconcile_total`, `rollops_drift_detected_total`
  and `rollops_rollout_outcomes_total` were registered but never incremented, so
  a scrape returned zeros. Each watcher tick now records its results, and the new
  `rollops_rollout_inflight_oldest_seconds` reports the oldest target held in
  deploying or verifying.
- **Scraping and alerts.** `deploy/kubernetes/rollopsd-monitoring.yaml` adds a
  ServiceMonitor and five alerts: reconcile errors, a rollout stuck mid-deploy,
  pod not ready, scrape down, and a stalled reconcile loop. Apply it after this
  version is running.
- **Kubernetes events in Loki.** `deploy/kubernetes/cluster-events.yaml` runs a
  one-replica Alloy that ships every event to Loki for 14 days. The API server
  keeps them for an hour, and the 09-19 investigation found them gone.
- **The database volume is replicated and kept.** `rollopsd-data` moved from a
  single-replica volume deleted with its claim to `longhorn-retain` (three
  replicas, Retain), and `rollopsd-infra.yaml` now names that class. Its old
  storageClassName hint sat under `metadata`, where it did nothing.
- **Dependencies.** `golang.org/x/net` v0.60.0 and toolchain go1.26.10 (#216).

An audit for the same bug class, an error read as a state, found twelve more:

- **`kubectl diff` errors are errors.** A failed diff printed nothing and read as
  "in sync", so an unknown live state passed as a verified rollback baseline.
- **FTP and SSH read errors are not "never deployed".** Only FTP reply 550 and a
  missing file over SSH count as absent.
- **Health checks that cannot reach the API server have no verdict.** They used
  to report unhealthy, which failed the gate and auto-rolled-back a healthy
  deploy. Both health gates now retry an error three times, 10 s apart.
- **The freeze is read from the store on every apply.** A freeze set by the CLI,
  or through another replica, never reached the leader. An unreadable freeze
  now blocks.
- **A store error blocks rollback** instead of skipping the baseline check or
  re-applying the failed manifest as its own "prior".
- **Undecodable rollout rows are refused by every reader.** The list kept them
  with empty fields while a load rejected them, wedging the target as busy.
- **An unusable stepper snapshot is recovered like a missing one** instead of
  failing every tick. Recovery now waits for the target lease, so it can no
  longer take over an Apply that is still running.
- **A rollout left in verifying is verified again** when live matches Git.
  Nothing re-ran its gate, so it was never promoted and its `dependsOn`
  dependents waited forever.
- **A plan error no longer stops an in-flight rollout from being stepped**, and
  neither does a permanent-failure hold. That hold now expires after 30 minutes,
  so one 401 during a credential rotation no longer stops a target until restart.
- **An analysis that ends on a measurement error fails.** Errors within the
  failure limit at the end of a run passed it with Prometheus unreachable.

## v0.34.11 - An interrupted rollout resolves itself

- **A rollout interrupted mid-flight no longer wedges its target.** The rolling
  path saves a rollout as `deploying`, applies, then saves it as `verifying`. A
  process that dies in between leaves a row that is in flight with no stepper
  snapshot: `Apply` is refused as `target busy`, `Tick` was refused as
  "deploying without a stepper snapshot", and nothing could clear either. The
  daemon did this to itself the first time it deployed itself — the apply it
  was running replaced its own pod. `Tick` now hands such a rollout to the
  post-deploy gate, which answers the open question by looking at the live
  target. Rollback is blocked on the way through: what reached the target is
  unknown, so the recorded prior is not a verified baseline, and restoring one
  of those over a healthy service is the 2026-09-19 incident.

## v0.34.10 - The daemon follows its own releases

The daemon runs the rollouts; the CLI only asks it to. So a client newer than
the daemon describes behaviour that is not in force — and that is what the
cluster looked like: `rollopsd:v0.34.3` running while this repository pinned
`v0.34.8`. Every release bumped a pin nothing applied.

- **rollops deploys rollops.** `rollops.yaml` (repo root) targets
  `rollops-system/deployment/rollopsd`, renders
  `deploy/kubernetes/rollopsd-deployment.yaml` and follows the released image
  (`imagePolicy`, `writeback: pull-request` because main is protected). Watch
  this repo with `path: rollops.yaml` and a release reaches the daemon on its
  own.
- **The daemon manages its Deployment and nothing else.** The install manifest
  is split: `rollopsd-infra.yaml` (namespace, cert-manager issuers and
  certificates, ServiceAccount, ClusterRole/Binding, PVC, Service) is applied
  once by a human, `rollopsd-deployment.yaml` is the object rollops rolls out.
  The daemon's ServiceAccount cannot get cert-manager `ClusterIssuers`, and it
  must never be able to rewrite the ClusterRole that grants it everything else —
  a workload that can widen its own permissions has none. While the self-managed
  manifest was the full install file, every reconcile was refused at the
  server-side dry run, applying nothing:

  ```
  clusterissuers.cert-manager.io "rollopsd-selfsigned" is forbidden: User
  "system:serviceaccount:rollops-system:rollopsd" cannot get resource
  "clusterissuers" in API group "cert-manager.io" at the cluster scope
  ```

  A fresh install now applies both files (`docs/deploy-kubernetes.md`).
- **The daemon manifest is the whole desired state of what it manages.** The
  Prometheus-operator RBAC (`podmonitors`, `servicemonitors`) was granted on the
  live cluster and never written down, so applying the file would have withdrawn
  it. Self-management makes that a real risk, so the rules are in the file.
- **A rollout in flight is stepped, never restarted.** The reconciler only
  looked for an in-flight rollout when the plan reported *no* change, so a
  target whose plan reported a change while a rollout was in flight could not
  progress at all: `Apply` refuses with `target busy`, once a minute,
  indefinitely. rollops' own daemon wedged this way on its first self-deploy —
  it applied its Deployment, `Recreate` killed the pod driving the rollout, and
  the replacement had no recorded state for the target, so it planned a create
  and was refused. The in-flight check now runs before the plan is consulted.
- **Version skew is visible.** Every gRPC response carries the daemon's version
  (metadata, so no proto change and an older daemon simply omits it).
  `rollops doctor` prints both versions and fails when they differ; a
  daemon-mode command prints a one-line warning after it runs.

## v0.34.9 - Roll back to what was running, or not at all

A production incident on 2026-09-19. A Deployment was updated outside rollops
(`kubectl set image`), so the last manifest rollops had recorded was a month
old. The next `rollops apply` was healthy but slow: old pods were still
terminating when the health check gave up. Auto-rollback then "restored" the
recorded manifest, replacing the running service with the month-old one: an
older image, and a spec missing environment variables that had been added since.

- **Auto-rollback checks its target was live.** Before deploying, the recorded
  rollback manifest is diffed against the live state. If they differ, or the
  diff can't be computed, auto-rollback is disabled for that rollout, and the
  reason is persisted (`rollback_blocked`) and audited. A failure then stops
  and reports instead of restoring something that was never running. The
  stamped checksum could not catch this, because an out-of-band edit leaves
  the stamp intact.
- **The Kubernetes health wait follows the resource's progress deadline.**
  `kubectl rollout status` waited a fixed 30s, so a rollout still draining old
  pods counted as unhealthy. It now waits up to `progressDeadlineSeconds`
  (Kubernetes' 600s default when unset) plus 30s. `rollout status` returns as
  soon as Kubernetes marks a Deployment `ProgressDeadlineExceeded`, so a
  genuinely stuck rollout fails just as fast as before.
- **The manual paths honour the same check.** `rollops abort` of a canary
  whose baseline wasn't live now halts it and re-applies nothing, with the
  reason in its note. `rollops rollback` refuses unless `--force`, because
  "the previous version" would otherwise be an older one.
- **A canary no longer wedges in `deploying`.** A step entered from its timer
  with a failing health gate recorded the failure, but the abort didn't fire,
  and the step's timer then never fired either. Whenever each tick arrived
  after the step's pause had elapsed, an unhealthy canary stayed `deploying`
  forever. It now fails like any other health-gate failure.
- **`rollops apply --wait [--wait-timeout 30m]`.** Without the daemon, a canary
  with timed pauses stopped at `deploying` and nothing advanced it. `--wait`
  runs the same engine steps `rollopsd` does (tick, then the post-deploy gate)
  until the rollout is promoted or rolled back. It never applies anything
  new. In daemon mode it watches instead.
- **The Kubernetes diff compares what apply sends.** Apply labels every
  resource with `rollops.klarlabs.de/target`, and the diff didn't. Every
  in-sync target therefore showed the label's removal as drift, in `plan`, in
  detect-mode verification, and in apply's own no-op check.

## v0.34.8 - Name the dangling Middleware before Traefik does

An Ingress whose `router.middlewares` annotation names a Middleware that is
neither in the same apply batch nor already live left Traefik unable to build
the router (#182). Preflight stops the half-apply; this release **warns** when
the reference itself is dangling — soft only, so a hand-applied Middleware
still in the cluster stays quiet.

Also closes the remaining #182 suggestions for the incident:

- suggestion 3 (v0.34.7): stop retrying permanent `Forbidden`
- suggestion 4 (this): warn on dangling Traefik middleware refs

## v0.34.7 - Forbidden is not a blip

After the Ingress/Middleware outage in #182, a permanent RBAC refusal
(`Forbidden`) still retried every reconcile interval with the same log line.
Waiting cannot heal missing ClusterRole rules.

Identical apply/preflight failures now escalate once and go quiet (#188):

- `Forbidden` / `Unauthorized` escalate on the **first** tick, audit once, then
  **hold** — further dry-run/apply attempts are skipped until desired state
  changes or the process restarts
- other identical errors still retry, but escalate once after ten identical
  ticks and stop repeating the same line every interval

#182 suggestion 4 (warn on dangling middleware references) is still open.

## v0.34.6 - Refuse the whole batch rather than apply half of it

An Ingress applied while the Traefik Middleware its `router.middlewares`
annotation named was rolled back on RBAC. Traefik never built the router; the
apex domain served 404. Neither target was wrong on its own — the breakage
lived only in the pair (#182).

Compensating rollback cannot fix that: rolling back a create means deleting,
and rollopsd deliberately holds no `delete` on PVCs, CronJobs, or middlewares.
So the batch must fail **before** it applies anything (#184 / #185):

- optional `pt.Preflighter` — skipped when absent (ftp/ssh/plugin unchanged)
- `kubernetes.Preflight` — `kubectl apply --dry-run=server` (full admission)
- watcher runs it across the repo and refuses the tick if any target objects

Also grants `traefik.io/middlewares` (`get/list/watch/create/update/patch`, no
`delete`) so the service account can manage what Ingress annotations reference
(#183).

And a wiring fix: `Engine.Preflight` had built targets through `step.Guarded`,
which drops optional capabilities, so every Kubernetes preflight was silently
skipped (#186). It now uses `BuildTarget`, same as Diff/Resources/Reap.

## v0.34.5 - Ready stayed green while nothing could fork

The v0.34.3 zombie leak left the pod `1/1 Ready` while every reconcile failed
with `cannot fork() for git-remote-https`. Process-group kill and `tini` as
PID 1 stop the leak; they do not turn a full cgroup into a restart.

`GET /livez` now returns 503 when the container cgroup's `pids.current` is
within 64 of a finite `pids.max` (cgroup v1 and v2). The deploy liveness
probe points at `/livez`; readiness stays on `/readyz` ("process is up").
Missing cgroups pass open so hosts without the controller do not flap.

Also hardens the CI `warden/gate` publisher so a cancelled sibling check run
from a re-triggered CI workflow is not treated as failure.

## v0.34.4 - A canary that saw one series, and a retirement that deleted nothing

Two production gaps that looked like "nothing happened":

### Analysis gated on one arbitrary series (#175)

`Prometheus.Query` took `Result[0]` of an N-series instant vector. A query
like `sum by (ecosystem) (…)` could pass the gate while one label value was
fully broken — no error, no warning, and Prometheus does not guarantee series
order, so which series decided the rollout was not even stable.

That is the same class of failure the analysis engine already refuses elsewhere
(empty result is an error; `failureLimit >= count` is rejected at construction).
Taking the first sample of a multi-series vector had none of that protection.

Fail closed: more than one series is now an error that names the count and an
example label set. When a multi-series vector is intentional, set
`metrics[].aggregation` to `max` | `min` | `sum` | `any` (`max` is the safe
default for a "badness" metric). Prefer narrowing the PromQL when a single
series is what you mean.

### Deleting a RolloutConfig left its resources running (#154)

Detection for vanished configs already existed, but reclamation was a no-op:
`BuildTarget` returns `*kubernetes.Target`, which did not implement
`pt.Reaper`, so `reapOnDelete: true` logged `target kind "kubernetes" cannot
reap` and left the Deployment serving with nothing in Git describing it.

`Target.ReapTarget` now forwards to the kubectl backend. Orphan reports name
the always-on target label and that deletion still requires `reapOnDelete`
(separate from `prune`). See `docs/prune-and-reap.md`.

Also bumps `golang.org/x/crypto` to v0.56.0 and `google.golang.org/grpc` to
v1.83.1 (govulncheck / nox), and adds a CI publisher for the required
`warden/gate` status so cloud PRs are not permanently blocked when the local
warden token cannot write commit statuses.

## v0.34.3 - The leak was git's child, not git

rollopsd accumulated about 11 PIDs a minute until it reached the container's
cgroup `pids.max` — 8050 in the affected cluster — after roughly twelve hours.
From then on *every* reconcile failed:

```
rollopsd: reconcile senat: watch: pull: git ... fetch origin main:
  exit status 128: error: cannot fork() for git-remote-https: Resource temporarily unavailable
```

No target in any watched project deployed. Merged writeback PRs were never
applied; deployments simply stayed on the old image. The pod reported `1/1
Ready` throughout, so a wedged controller looked exactly like a healthy one,
and the only evidence was these log lines.

The obvious fix was the wrong one. `internal/git` already used `cmd.Run()`,
which is Start+Wait, and `git` was always reaped correctly — which is why the
leak survived inspection. It sits one level down, and the error text names it:
`git` forks `git-remote-https`, `exec.CommandContext` signals only the DIRECT
child on cancellation, so the helper is orphaned. It reparents to PID 1, and
PID 1 was the Go binary itself, which never reaps a child it did not start.
Every cancelled fetch left a permanent zombie.

Two fixes, because they close different holes:

- `internal/git` runs git in its own process group and cancels by killing the
  **group**, so the helper dies with it. `WaitDelay` bounds the wait
  afterwards — the orphan holds the output pipes open, so `Wait` would
  otherwise block in the very path meant to clean up. This removes the cause.
- `tini` is now PID 1 and reaps any orphan regardless of origin. This removes
  the class, so the next tool that forks a helper does not reintroduce a
  twelve-hour outage.

The process-group helpers move to `internal/procgroup`, shared with
`pluginhost` instead of duplicated. `pluginhost` already had a correct copy,
which is why plugins never showed this — the pattern was known, just never
applied to the git path.

Still missing, and worth its own change: nothing detects the wedged state.
Readiness stays green while every reconcile fails. A liveness probe comparing
`pids.current` to `pids.max` would turn a silent twelve-hour outage into a
restart.

## v0.34.2 - The clones did not fit in /tmp

The read-only root filesystem added with the hardened `securityContext` sends
every write to the `/tmp` emptyDir, and `/tmp/rollops-repos` holds a git clone
of each watched repository. Measured on the live daemon: 117Mi across 11
repos, already close to double the 64Mi ceiling.

So the ceiling was enforced. The pod was evicted, rescheduled, and evicted
again roughly every 30 seconds:

```
Warning  Evicted  Usage of EmptyDir volume "tmp" exceeds the limit "64Mi"
```

Nothing reported it as a failure. `kubectl rollout status` said "successfully
rolled out" throughout, because a replacement pod was always coming up and the
deployment never stopped having one ready — only the event list showed the
loop. Found by watching the pods after applying rather than trusting the
rollout to say so.

`/tmp` is now 2Gi, which keeps the intent the original comment states — bound
the cache so it cannot consume the node's ephemeral storage — at a size the
workload actually needs, with room for the clones to grow and for repos to be
added. `kubecache` stays at 64Mi; nothing suggested it is short.

## v0.34.1 - The builder is Alpine again

Dependabot #152 bumped the `golang` base image digest across *variants* — same
repository, Alpine to Debian — while the builder stage still runs `apk`. Every
image build since 28 August failed with `apk: not found`, including v0.34.0's,
so that release published binaries and no container.

Repinned to `golang:1.26-alpine` by digest, with the variant named in a comment
so the next such bump is reviewable rather than an unreadable digest swap.
Verified by building the image for linux/amd64 before tagging.

## v0.34.0 - A proposal that is actually open

### A branch carrying the bump is not proof a pull request exists

`proposeViaPR` returned early whenever the proposal branch already contained
the computed bump, treating that as evidence a proposal stood. It is not: the
pull request can be closed by a person, or never have been opened because the
cycle that pushed the branch then failed at `OpenPullRequest`.

Nothing recovered from that. Every later cycle took the early return, reported
`pending`, and proposed nothing, so the bump sat on a branch nobody was looking
at while the target waited for a merge that could not happen. The STUCK
escalation from #98 fired correctly and described a wait that no amount of
waiting would end.

Seen in production: two pet-medical targets sat `pending` for twelve days, their
`rollops/image/*` branches ahead of `main`, with no open pull request.

The fix separates two questions the early return had merged — does the *branch*
carry this bump (do not commit; committing rewrites it and the force-push
cancels the CI the proposal is waiting on), and does a *pull request* exist
(open one if not). `OpenPullRequest` is already create-or-find and pushes
nothing, so ensuring the proposal is safe on the path that must not touch the
branch.

A failure to ensure the proposal is now an error where it used to report
`pending`. A proposal that cannot be opened is not something to wait for; it is
the reason the wait would never end.

### The plugin public key path is guarded

`ROLLOPS_PLUGIN_PUBLIC_KEY` now rejects dot-dot before the read. Not because the
env var is attacker-controlled — whoever sets the daemon's environment can
already read any file it can — but because a key path assembled from a template
or a chart value is the ordinary way an operator ends up with one they did not
mean, and a verification key read from the wrong file fails open in the sense
that matters: every plugin then verifies against something else.

Both taint waivers are now tied to tests that fail closed, so the guard's
removal is caught by the suite rather than trusted to a baseline entry.

## v0.33.1 - Dependency refresh

Patch release so the tagged image matches `main` after #146.

### Dependencies (#146)

- Go: auth-go 0.7, fortify 1.10, mcp 1.27, statekit 1.13.3, x/crypto 0.55,
  protobuf 1.36.12, plus transitive refresh.
- UI lockfile within semver (vue / esbuild).
- Docker: refreshed `golang:1.26-alpine` and `alpine:3.20` digests; kubectl
  **v1.31.14**.
- MCP Streamable HTTP: clients must send `Mcp-Method` and
  `MCP-Protocol-Version` (documented in agent-operator).

### Deploy pin

`deploy/kubernetes/rollopsd.yaml` pins `ghcr.io/klarlabs-studio/rollopsd:v0.33.1`.


## v0.33.0 - Escalate from evidence

Plan no longer returns a mystery boolean. Agents see *why* the gate fired.

### Legible history on plan (#144)

When `spec.risk.history` is configured, plan (MCP / HTTP / gRPC / CLI) returns
`recent_failures` (rolled-back count in lookback) and a citeable `reason`
alongside `risk_score` / `needs_approval` / `sensitive`.

### Public proof walkthrough

`docs/agent-walkthrough.md` is the stranger-facing Claude/Cursor narrative.
Examples teach `sensitive: '… || recentFailures >= 2'` with history.

### Deploy pin

`deploy/kubernetes/rollopsd.yaml` pins `ghcr.io/klarlabs-studio/rollopsd:v0.33.0`.


## v0.32.0 - Agent loop as product

Agents (and every other surface) can see risk *before* apply, and the Claude /
Cursor dogfood path is documented as the public USP.

### Risk on the plan (#142)

`Engine.Plan` attaches `EvaluateRisk` when `spec.risk` is configured. MCP,
HTTP, gRPC, and CLI expose `risk_score`, `needs_approval`, and `sensitive`.
Status and apply carry `risk_score`; status includes actor attribution.

### Published agent path

`docs/agent-operator.md` covers MCP client config for Cursor and Claude
Desktop, escalate-when-`needs_approval`, canary pause/abort, history, and
opt-in cosign (`ROLLOPS_COSIGN_KEY`). Snippets under `examples/agent-loop/`.

### Heterogeneous demo

`examples/hetero/` — one SSH and one Kubernetes `RolloutConfig` under the same
narrative. Matrix/git generators stay out.

### Deploy pin

`deploy/kubernetes/rollopsd.yaml` pins `ghcr.io/klarlabs-studio/rollopsd:v0.32.0`.


## v0.31.0 - Make it real, then multi-cluster

Advertised behaviour matches the daemon, and a single `RolloutSet` can fan out
across a cluster registry with a fleet view agents can read.

### Make it real (#135)

Trust, agent, canary, and the small GitOps wedge from
`docs/design/make-it-real.md` are on the default path: freeze persists across
restart; CLI and daemon share `internal/boot`; risk scores land on the rollout;
Vault+Env secrets and opt-in analysis wire when configured; traffic
`SetWeight` failure aborts the step; image-automation `current` only when the
scanner identity equals the Git pin; CLI cannot skip freeze/secrets/audit; gRPC
uses TLS when `ROLLOPS_TLS_*` is set.

Agents get an unbound `agent-deploy` role plus MCP `list` / `history` / `drift`.
Canaries are tick-driven with pause / resume / abort on CLI, HTTP, gRPC, MCP,
and `/ui`, and plan/doctor name bake vs traffic canary honestly.

GitOps: GitHub HMAC webhook (`POST /v1/hooks/github`), `RolloutSet` **list**
generator, Kubernetes `ignoreDifferences`, and `dependsOn` waits.

### Multi-cluster Phase 2–3a (#136–#139)

- **Cluster registry** from `ROLLOPS_CLUSTERS` and a `RolloutSet` **cluster**
  generator with `matchLabels`.
- **Fleet status** — `rollops fleet`, `GET /v1/fleet`, gRPC `FleetStatus`, and
  MCP `rollouts.fleet` (`web: 9/10 promoted`).
- **Plan/doctor** expand a `RolloutSet` to all N members; **apply** of a set is
  refused (the watcher owns fan-out). Absolute-path guard on the registry file.

Matrix/git generators stay out (TDD).

### Image automation stuck signal

A wait that stops looking like one escalates to STUCK after consecutive
awaiting ticks (#98 companion on main).

### Deploy pin

`deploy/kubernetes/rollopsd.yaml` pins `ghcr.io/klarlabs-studio/rollopsd:v0.31.0`.


## v0.30.0 - Verdicts you can check

Both changes here fix a signal that could not fail visibly.

### Image automation records what it resolved

`current` was unfalsifiable. A target reported it for eighteen hours while the
registry had moved, and because only the verdict was recorded there was
afterwards no way to tell a correct match from a bad resolution — the
observation behind it was gone.

`Process` now returns an `ImageStatus` carrying the identity the registry
offered and the identity Git pins, and the reconcile summary prints it beside
the outcome:

```
klarlabs-klarlabs-site=current(sha256:da334a515126)
pet-medical-web=pending(sha256:2f08b1adf9eb->sha256:4fe22ed806aa)
```

One line is now enough to check a verdict against the registry by hand.
Behaviour is unchanged; this records what was already being computed and
discarded. Completes klarlabs-studio/rollops#98.

### The taint-analysis plugin is required

The shared CI installed it with `continue-on-error`, so a registry outage
produced zero taint findings — indistinguishable from a clean scan. Declaring
the plugin required makes nox record the miss in `meta.degradations`, which the
shared go-ci gate fails on. (#95, part of klarlabs-studio/.github#14.)


## v0.29.0 - Image automation says what it did

Two fixes to the same blind spot: image automation could not be told apart from
doing nothing, and it acted on that confusion by re-proposing forever.

**A standing proposal is no longer re-pushed.** `CommitFileOnBranch` rebuilds the
proposal branch from the tracked branch and commits, so it produced a new commit
every reconcile — identical content, later timestamp, different sha — and
rollopsd force-pushed it. A repository whose CI sets
`concurrency.cancel-in-progress` then had every run cancelled by the next push
60 seconds later, so the checks the pull request was waiting on could never
finish and auto-merge never fired. Three private repositories accumulated 864
workflow runs in 78 minutes this way and could not land their bumps at all.
Automation now compares the proposal branch on the remote against the bump it is
about to make and, when they already match, does nothing.

**Upgrade note:** if you use `writeback: pull-request` on a repository whose CI
cancels in-progress runs, you want this release. Public repositories were
affected too; they just were not billed for it.

### Fixed — a standing proposal is no longer re-pushed every reconcile

`CommitFileOnBranch` rebuilds the proposal branch from the tracked branch and
commits, so it produced a new commit — identical content, later timestamp, a
different sha — on every reconcile, and rollopsd force-pushed it. A repository
whose CI sets `concurrency.cancel-in-progress` then had each run killed by the
next push 60 seconds later, so the checks the pull request was waiting on could
never finish and auto-merge never fired.

Observed in production: three repositories accumulated roughly fifty cancelled
runs each, and their image bumps could not land at all. Any repository whose CI
takes longer than the reconcile interval was affected — which is most of them.

Image automation now compares the proposal branch on the remote against the bump
it is about to make and, when they already match, does nothing: no commit, no
push, no second pull request. That is what `pending` was for; it was previously
unreachable, because the check was "did I make a commit" and a fresh commit is
always made.

### Fixed — a waiting deploy is no longer reported as `current`

The reconcile summary had one word for two opposite states. `Process` returns
`ref=""` for a pull-request proposal exactly as it does for a target with
nothing to do — deliberately, since PR mode must not deploy in the same cycle —
and the summary turned both into `=current`. So a proposal that never merged
reported `current` on every cycle, forever, while the deploy never happened.
Nothing in the logs, the summary, or the exit status distinguished it from a
healthy target; the only symptom was the running target quietly serving an old
image, discovered by looking at the target itself.

Image automation now reports what it actually did:

| outcome | meaning |
|---|---|
| `disabled` | no `imagePolicy`, or `mode: none` — no check was performed |
| `current` | the registry offers nothing Git does not already pin |
| `bumped` | the tracked branch carries the bump; deploying this cycle |
| `proposed` | a PR carrying the bump was opened or refreshed — **Git has not adopted it** |
| `pending` | the proposal branch already carries it, still unmerged |
| `error` | the cycle failed |

`proposed` and `pending` also log a line each cycle naming the target as waiting
on Git rather than deployed, so the wait is visible while it is still short.
`current` now means one thing only.

This is an observability fix, not a behaviour change: what rollopsd deploys, and
when, is unchanged.

## v0.28.0 - Deploy through a protected branch

Image automation could not deploy to a repository whose branch is protected.
rollopsd writes an image bump by committing it to the tracked branch and
pushing — and a branch that requires pull requests or status checks rejects that
push (`GH006: Changes must be made through a pull request`). The failure was
quiet: the config showed `=error` in the reconcile summary and the target simply
stopped updating, with nothing but a daemon log line to say why.

**New: `imagePolicy.writeback: pull-request`.** The default stays `push`, so
existing configs are unchanged. In the new mode rollopsd never writes the
tracked branch. It commits the bump on a deterministic branch
(`rollops/image/<config-name>`), pushes it, and opens — or refreshes — a pull
request into the tracked branch, enabling GitHub auto-merge so the change lands
the moment its required checks pass.

The load-bearing property is that PR mode **does not deploy in the same cycle**.
The bump lives only on the PR, so the cluster never leads Git; the deploy happens
through the ordinary reconcile once the PR merges and the tracked branch advances
to carry it. A protected branch and the running target stay consistent.

```yaml
imagePolicy:
  mode: digest
  allowMutableTags: true
  writeback: pull-request   # default: push
```

- **Idempotent.** A duplicate-head response is resolved to the existing PR and
  reused, so polling every interval neither errors nor spawns pull requests.
- **Auto-merge is best-effort.** A repository with auto-merge disabled (or a
  token lacking permission) still gets the PR opened and waits for a human —
  writeback is unblocked either way, never stuck in an error.
- GitHub only for now.

### Upgrading

- No action for `push`-mode configs; behaviour is unchanged.
- For a config on a protected branch, set `imagePolicy.writeback: pull-request`.
  The daemon's git token needs **`pull-requests: write`** in addition to the
  existing contents read+write (a GitHub App installation or a PAT scoped to the
  config repo). Only upgrade the configs after the daemon is on v0.28.0 — an
  older daemon rejects the unknown `writeback` field.

## v0.27.0 - One post-deploy gate, and secrets that stay in the daemon

This release closes a class of bug rather than a single one: the automatic and
manual paths through the post-deploy gate had drifted apart, gate by gate, and
now share a single implementation. It also fixes a secret-exposure bug found
while auditing where MCP tokens live. **Four behaviour changes — see Upgrading.**

- **Config-sourced commands no longer inherit the daemon environment.** Rollops
  runs commands the repo config names (smoke tests, database migrate/rollback
  hooks), and the confinement policy treats that config as untrusted. Those
  commands were spawned with no `cmd.Env`, so they inherited the daemon's whole
  environment — `ROLLOPS_MCP_TOKENS`, `ROLLOPS_ADMIN_TOKEN`, `ROLLOPS_UI_PASSWORD`,
  `ROLLOPS_REGISTRY_TOKEN`, the OIDC settings, and any platform-injected cloud
  credentials. A poisoned or simply careless repo could read every daemon secret.
  The plugin host already confined its subprocess environment; both paths now
  share one implementation. A confined command gets `PATH`/`HOME`/`TMPDIR` plus
  whatever `ROLLOPS_ALLOWED_ENV` names, and `*` restores full inheritance. Unlike
  the other confinement controls this one is **default-on** — withholding secrets
  should not require configuration. See `docs/command-confinement.md`, which also
  documents the three previously undocumented confinement controls. (#75)

- **`rollops verify`: dry-run the post-deploy gate.** A new verb that answers
  "would this promote?" It runs the same health, smoke and metric-analysis gates
  as the automatic path, reports each one (`pass` / `fail` / `skipped` /
  `not-run`), and **changes nothing** — no phase transition, no promotion, no
  rollback, no history entry. A failing gate is a result, not an error; errors
  are reserved for operational failures, which fail closed. The CLI exits
  non-zero on a failed gate, so `rollops verify <id> && rollops promote <id>`
  composes. Available on the CLI, `POST /v1/verify`, `RolloutService.Verify`, and
  the `rollouts.verify` MCP tool. Authorized as **promote** permission, not a read
  permission: the gates really run, and a smoke test executes a command on the
  daemon host. See `docs/verify.md`. (#74)

- **`promote` enforces exactly what `verify` dry-runs.** Manual promotion had
  accumulated gates piecemeal — metric analysis in #65, the smoke test in #72,
  health never — which left `verify` able to report a failure `promote` would
  shrug off. Promotion now gates on health, smoke and analysis, in that order,
  from descriptors captured on the rollout at deploy time. `promote --force`
  (`-f`, and `force: true` on the HTTP/gRPC/MCP surfaces) is the break-glass
  override for when a gate is itself wrong — a flaky probe, a metrics backend
  that is down. The bypass is never silent: it is recorded on the rollout's note
  and in the audit trail, attributed to the caller. The web console never forces.
  (#65, #72, #74)

- **Promotions are audited.** `audit.ActionPromote` was defined but never
  emitted, so nothing recorded who completed a rollout. `Promote` now takes the
  actor identity, as `Approve`/`Reject` already did, and every promotion —
  forced or not — lands in the audit trail. (#74)

- **One gate runner behind both paths.** The automatic path (`VerifyOrRollback`)
  and the manual paths now resolve the same gate set and execute it through one
  runner, with one ordering and one short-circuit rule. Tests assert that a dry
  run's verdict matches both what `VerifyOrRollback` decides and whether
  `Promote` succeeds — so the two can no longer disagree silently, which is how
  the missing gates went unnoticed in the first place. (#74)

- **MCP bearer tokens can be loaded from a file, and rotated without a restart.**
  `ROLLOPS_MCP_TOKENS_FILE` points at the same JSON as `ROLLOPS_MCP_TOKENS`,
  typically a mounted Secret. Token material no longer has to sit in the daemon
  environment, where it is inherited by subprocesses and visible in
  `/proc/<pid>/environ`, `docker inspect` and crash dumps. `SIGHUP` now reloads
  the tokens alongside the RBAC policy, through an atomic swap, so an in-flight
  request never sees a half-applied rotation. Startup fails closed when the token
  source is unreadable (there is no known-good state to keep); a failed **reload**
  keeps the current tokens, so a typo cannot lock every agent out mid-flight. The
  env var still works, and the file wins when both are set. See
  `docs/mcp-tokens.md`. (#76)

- **Per-caller MCP authentication.** Each MCP caller presents a bearer token
  resolving to a distinct agent identity, so RBAC authorizes each caller as
  itself instead of treating every connection as one fixed agent. The surface is
  **fail-closed**: with no tokens configured, or a token that does not resolve,
  the request is rejected before any tool runs — there is no fallback identity.
  (#66)

- **Docs and CI.** A git-auth migration runbook for moving off the classic PAT to
  per-org GitHub Apps, with copy-paste templates (#68). Markdown- and
  `memory/`-only pull requests now run CI, so they can satisfy the required
  checks instead of needing an admin merge (#63).

### Upgrading

1. **Configure MCP tokens before deploying** if you serve MCP. The surface is
   fail-closed, so a deploy without tokens rejects every agent call. Prefer
   `ROLLOPS_MCP_TOKENS_FILE`.
2. **Check your smoke tests and database hooks for environment reads.** They no
   longer inherit the daemon's environment. Name what they need in
   `ROLLOPS_ALLOWED_ENV`, or set `ROLLOPS_ALLOWED_ENV=*` to keep the old
   behaviour while you migrate.
3. **A manual promote can now be refused.** If a rollout's config declares a
   smoke test or metric analysis, or its target is unhealthy, `promote` runs
   those gates and stops on failure. Use `rollops verify <id>` to see which gate
   would fail, and `promote --force` to override.
4. **Rollouts deployed before this release** report their smoke and analysis
   gates as `skipped`. Both descriptors are captured on the rollout at deploy
   time (migrations `0008` and `0009`, applied idempotently on an existing
   database), so rollouts that predate them carry none. The health gate always
   runs.

## v0.26.0 - Referenced manifest sources (Kustomize / Helm / file)

- **`manifestFrom`: reference manifests instead of inlining them.** The Kubernetes
  target can now resolve its desired manifest from a referenced source rendered at
  plan/apply time — `manifestFrom: { path | kustomize | helm }` — instead of
  requiring the full Deployment inlined under `spec.target.spec.manifest`. Teams
  that manage manifests with Kustomize overlays or Helm no longer keep a second,
  drift-prone inline copy. Relative paths resolve against the config file's own
  directory; Kustomize/Helm are rendered by shelling out to `kubectl kustomize` /
  `helm template` (no Kubernetes SDK pulled into the core). `manifestFrom` is
  exclusive, but the existing inline `manifest` and legacy flat keys keep working
  unchanged. `rollops plan` now prints the rendered manifest and `rollops doctor`
  probes for `kubectl`/`helm`. Referenced sources key drift off the **rendered
  output**, so an edit to a referenced Kustomize/Helm/path file is detected even
  under shallow verification. (#57, #58)
- **Rollback restores exactly what was deployed.** For referenced sources the
  rendered manifest bytes are captured at apply time and persisted with the
  rollout, so a rollback re-applies the exact deployed manifest instead of
  re-rendering the source — which could differ if the referenced files changed
  since, or be unavailable where no checkout is at hand (the manual CLI / web UI /
  MCP / HTTP API / gRPC rollback path). (#59)
- **Path confinement + safe rendering.** Referenced paths are confined to the
  config-file root (absolute paths and `..` escapes rejected); Kustomize/Helm run
  at safe defaults (no exec plugins, no post-renderer). Remote Kustomize/Helm URLs
  pass through unchanged.

## v0.25.0 - Image tag pagination

- **Image automation follows tags/list pagination.** The registry tag scan now
  follows pagination on the OCI `tags/list` endpoint, so the newest tags on
  registries that paginate are no longer missed and a freshly published tag is
  reliably detected. (#55)

## v0.24.0 - Image-automation coverage log

- **Per-tick image-automation coverage summary.** Each reconcile now logs one line
  per repo naming EVERY config and its image-automation decision, e.g.
  `image automation senat: 3 config(s) [senat-api=current senat-runtime=bumped senat-web=current]`.
  Previously only bumps and errors logged, so a config that was never considered
  (or silently up-to-date) was indistinguishable from one that was — a skip was
  invisible. Bumps and errors still get their own detailed line.

## v0.23.0 - Decouple image automation from reconcile

- **Reconcile: image automation no longer starved by a blocked rollout.** In a
  repo of many configs, `tickOne` interleaved the two phases per config — image
  automation (registry scan + git bump) then reconcile (a health-gated progressive
  rollout that BLOCKS while it advances). So a slow or stuck rollout for one config
  starved the image bumps of every config after it in the loop, and a freshly
  published tag could sit undeployed indefinitely. Split into two phases: image
  automation for EVERY config first, then reconcile each — detecting a new tag and
  committing it to Git no longer depends on any other target's rollout finishing.
  Regression-tested (`TestWatcher_ImageAutoDecoupledFromReconcile`).

- **Deploy: fix the mTLS CA chain.** The v0.21.0 Kubernetes manifest issued the
  server cert directly from a self-signed `ClusterIssuer`, so the mounted
  `ca.crt` was the server's own leaf and no client cert could ever verify —
  mutual TLS was effectively non-functional. Reworked to a proper chain
  (self-signed issuer → root CA `Certificate` → CA `Issuer` → server + client
  certs), so client certs issued from the same CA `Issuer` verify against
  `ROLLOPS_TLS_CLIENT_CA`. Added `deploy/kubernetes/rollops-client-cert.example.yaml`
  for issuing per-caller client certs, and corrected `docs/tls.md`. Deploy-only;
  no daemon code or image change.
- **Deploy: make the manifest safe to re-apply.** The `rollopsd-watch` ConfigMap
  (a repo's live reconcile list) is no longer defined in `rollopsd.yaml` — a
  wholesale `kubectl apply` would have overwritten a running fleet's watch list
  with the 2-repo example. Moved it to `deploy/kubernetes/rollopsd-watch.example.yaml`
  (create once, manage separately). Flagged the `rollopsd-data` PVC and its
  storageClass as environment-specific, since the Deployment's `claimName` must
  match the PVC that actually holds the SQLite DB.

## v0.21.0 - Native TLS + mTLS (zero-trust transport)

rollopsd now terminates TLS itself on every network listener instead of relying
on a plaintext bind behind a proxy. The posture is zero-trust by default.

- **TLS 1.3 on every non-loopback listener** (HTTP, gRPC, MCP). Certs come from
  `ROLLOPS_TLS_CERT` / `ROLLOPS_TLS_KEY` (server keypair, PEM).
- **mTLS on the machine control plane.** With `ROLLOPS_TLS_CLIENT_CA` set, the
  programmatic REST API, gRPC, and MCP require a verified client certificate.
  The REST API and web console share one HTTPS listener
  (`VerifyClientCertIfGiven`); the API handler rejects requests without a
  verified client cert (`401`), giving per-surface mTLS on a single port.
- **The web console (UI) stays server-TLS + OIDC/session auth** — it does not
  require a client cert, because browsers can't present one.
- **Certificate hot-reload.** The server cert is served through a
  `GetCertificate` callback that re-reads the keypair when the file's mtime
  changes, so cert-manager (or any) rotation is picked up without a restart; the
  last-good keypair is kept in service across a transient bad rotation.
- **Deploy:** the bundled Kubernetes manifest now issues the server cert via a
  cert-manager `Certificate` (self-signed `ClusterIssuer` default — swap for your
  real CA), mounts `rollopsd-tls`, binds `:8443`, and probes over HTTPS. See the
  new `docs/tls.md` for env vars, per-surface behavior, client-cert issuance, and
  the loopback+mesh alternative.
- **BREAKING: `ROLLOPS_ALLOW_PLAINTEXT` is removed.** A non-loopback bind now
  requires `ROLLOPS_TLS_CERT` / `ROLLOPS_TLS_KEY` — there is no override. **Action
  required:** either provide a server keypair (and optionally a client CA for
  mTLS), or bind loopback (`ROLLOPS_ADDR=127.0.0.1:...`) behind a reverse proxy /
  sidecar mesh that provides encryption at the network boundary. A deployment
  that previously set `ROLLOPS_ALLOW_PLAINTEXT=1` on a routable bind will now
  refuse to start until TLS is configured.

## v0.20.0 - Security Hardening: Rollback Safety, Console RBAC, Supply Chain, Confinement

A deep security-and-correctness review of the whole daemon — reconcile/apply,
progressive delivery, the plugin host, the git/image supply chain, secrets, and
the control-plane APIs — surfaced and closed 3 critical, 12 high, and a batch of
medium/low issues. All fixes ship with tests.

### Rollback & progressive-delivery safety
- **Crashloop-on-arrival now auto-rolls-back.** A health-gate failure *during* a
  deploy previously marked the rollout `rolled-back` but left the broken version
  live; it now reverts to the last-good manifest when `rollback.auto` is set.
- **Rollback restores traffic and disables the flag.** Canary weight is reset to
  stable and the coupled feature flag disabled on every rollback path — a failed
  canary no longer keeps serving production traffic. The delivery descriptor is
  persisted, so manual and agent rollbacks reset it too.
- **Reconcile rolls back to the prior manifest**, not the just-applied one.
- **Fail-closed gates.** A drift/deep-diff error under `verification: full` and a
  post-deploy target-build error now count as failures instead of silently
  passing; metric analysis rejects an impossible `failureLimit >= count` config
  that could promote a canary which failed every check.
- **Emergency freeze is honored** by scheduled applies and by approvals; approval
  enforces four-eyes (approver != initiator; opt out with
  `ROLLOPS_ALLOW_SELF_APPROVE=1`).

### Access control & transport
- **The web console now enforces RBAC.** Console actions run as the authenticated
  principal (OIDC identity + groups, or the configured UI user) and are checked
  against the same policy as the API — previously every console action ran as a
  hardcoded `admin`. Audit is now correctly attributed.
- **JWKS refresh hardened** against an unauthenticated DoS (client timeout,
  off-lock fetch, single-flight, unknown-kid negative cache). Constant-time
  bearer-token comparison; explicit HTTP server timeouts.
- **Plaintext bind is fail-closed.** The daemon refuses a non-loopback HTTP/gRPC
  bind without TLS unless `ROLLOPS_ALLOW_PLAINTEXT=1`. **Action required:** a
  deployment that binds `:8080` behind a TLS-terminating proxy/ingress must set
  `ROLLOPS_ALLOW_PLAINTEXT=1` — the bundled Kubernetes manifest now does.

### Supply chain
- **Digest pins are preserved** across semver image updates — no silent
  immutable->mutable downgrade; semver updates re-pin to the resolved digest.
  Optional `spec.imagePolicy.allowedRegistries`.
- **Registry credentials are bound to the registry host** and no longer sent to
  an attacker-controlled Bearer `realm` (or over cleartext).
- **Poisoned-repo hardening:** config reads reject symlinks and are size-capped
  (no OOM); optional `ROLLOPS_REQUIRE_SIGNED_COMMITS` commit-signature gate;
  anchored tag-filter patterns; overflow-safe semver parsing.

### Plugin host
- **Plugins no longer inherit the daemon's environment.** An explicit allowlist
  (`ROLLOPS_PLUGIN_ALLOWED_ENV`, deny-by-default) replaces full `os.Environ`
  inheritance, so a plugin can't read the daemon's secrets. The manifest RPC is
  deadline-bounded (a stalled plugin can't hang the daemon). Optional
  `--require-signature` / `ROLLOPS_PLUGIN_REQUIRE_SIGNATURE`; unknown plugin risk
  classes fail closed; orphaned plugin process groups are reaped on launch error.

### Multi-tenant confinement (opt-in, default off)
- `ROLLOPS_ALLOWED_COMMANDS` — allowlist config-sourced smoke/DB commands,
  preventing arbitrary command execution from repo config.
- `ROLLOPS_ALLOWED_NAMESPACES` — restrict applies to named Kubernetes namespaces.
- `ROLLOPS_CONFINE_TARGET_CLUSTER` — ignore repo-supplied `kubeconfig`/`context`
  so a tenant repo cannot target another cluster.

## v0.18.0 - Interface Completeness: Every Op on Every Surface

Every rollout operation is now reachable from every interface (CLI, gRPC, REST,
MCP, UI), surfaced during an end-to-end wiring audit. All additive.

- **Rollout note in Status.** The latest transition note (e.g. `database
  rollback: succeeded`, a post-promote migration failure) is persisted on the
  rollout row and returned by Status over gRPC, REST, and MCP — previously only
  CLI/UI history showed it.
- **Promote / Approve / Reject over gRPC, REST, and MCP.** These were UI-only
  (approve/reject) or CLI-in-process (promote); agents and CI can now drive them.
  Approve/reject use `rollouts.approve`; promote uses the new `rollouts.promote`
  permission.
- **CLI `approve` / `reject`** subcommands; **UI Promote button** (shown while a
  rollout is verifying) and the rollback modal's **Force** checkbox.
- **Emergency freeze on every interface.** The kill-switch (`security.Freeze`)
  is now runtime-togglable everywhere — `rollops freeze [reason]` / `unfreeze`,
  the `Freeze` gRPC RPC, `POST /v1/freeze`, the `rollouts.freeze` MCP tool, and a
  UI freeze toggle + banner — gated by `rollouts.freeze`. While frozen, applies
  are blocked but promote/rollback stay available so recovery is never blocked.
  State is in-memory and does not survive a daemon restart.

## v0.17.0 - Enterprise Hardening: DB Lifecycle, RBAC, SSO, Supply Chain, Gateway Routing

Hardening surfaced by dogfooding the keel→Rollops fleet cutover and by closing
the remaining gaps against ArgoCD/Flux/Argo Rollouts. All changes are additive
and backward-compatible.

- **Database lifecycle.** A `spec.database` block makes schema changes a
  first-class part of the rollout (Flagger does this via DIY webhooks; Rollops
  makes it config):
  - `migrate` runs a forward migration at deploy time (`when: pre-deploy`,
    default) or after promotion (`when: post-promote` — contract / backfill); a
    failed pre-deploy migration aborts the deploy.
  - `rollback` (supersedes the deprecated `spec.rollback.database`, still
    honoured) now runs on **every** rollback path — manual and agent, not only
    auto — via a command persisted on the rollout.
  - `backwardCompatible` gates rollback: a release that ran a
    non-backward-compatible migration with no reverse command is **blocked**
    unless forced (`rollback --force`, `force: true`); auto-rollback bypasses.
  - `rollops plan` previews the pending migration.
- **Image automation.** Digest-pinned `image` refs under a semver policy are
  migrated once to the matching semver tag (reverse digest→tag lookup), so semver
  automation can take over.
- **Per-repo least-privilege git auth.** GitHub App installation tokens —
  short-lived, auto-rotating, per-installation (multi-org) — minted from an app
  key (`githubAppId`/`githubInstallationId`/`githubAppPrivateKeyFile` in
  `watch.json`). Replaces sharing a broad PAT across repos.
- **RBAC, configurable.** `ROLLOPS_POLICY_FILE` defines custom roles + bindings
  (incl. `group:` from OIDC) without recompiling; env-scoped grants now work via
  `spec.target.env`; **SIGHUP hot-reloads** the policy (atomic swap, bad file
  kept-current).
- **SSO depth.** OIDC now verifies RS256/384/512 and ES256/384/512 against the
  IdP's **JWKS** (cached, key-rotation aware) with optional OIDC discovery —
  no shared secret or external proxy needed. HS256 still supported.
- **Plugin supply chain.** Optional **cosign** signature verification
  (`ROLLOPS_PLUGIN_PUBLIC_KEY`, stdlib ECDSA/Ed25519/RSA) on top of the sha256
  pin; `needs_confirmation` is now a load-time gate (`ROLLOPS_PLUGIN_CONFIRM`);
  per-tool risk class feeds effective-risk policy admission.
- **Built-in Gateway API traffic router.** `trafficRouting.provider: gateway`
  shifts canary weight by patching an `HTTPRoute`'s `backendRefs` — progressive
  delivery with no plugin to install. Plugin routers remain for other meshes.

Note: a plugin declaring `needs_confirmation` will not load unless named in
`ROLLOPS_PLUGIN_CONFIRM` (or `*`). No shipped plugin declares it.

See also `docs/design/multi-cluster-scale.md` — a draft RFC scoping
ApplicationSet-style multi-cluster fan-out (not yet implemented).

## v0.16.0 - Fleet GitOps: Many-App Reconcile, Private Repos, Image Automation

Everything needed to run a whole cluster's rollouts from Git — a keel
replacement, validated by migrating a live production fleet (28 deployments) off
keel onto Rollops.

- **Many configs per repo.** `config.LoadAllFromDir` — a watched repo path can be
  a directory; the reconciler loads and reconciles every `*.yaml` independently,
  so one repo (or many) manages a whole cluster.
- **Private config repos.** `ROLLOPS_WATCH` entries accept `token`/`tokenFile`/
  `deployKeyPath`; the git layer now actually applies an https token (previously
  declared but unused) as an `Authorization` header, never written to disk.
- **Registry-poll image automation** (`imagePolicy`). The daemon scans the
  registry (Docker Registry v2 + bearer challenge; ghcr/Docker Hub/…) for newer
  tags of `spec.target.spec.image` and writes the bump back to Git (commit +
  push) — the keel-style "new tag → deploy", GitOps-native:
  - semver modes `major`/`minor`/`patch`/`any` (+ optional tag pattern); commit-
    SHA and `latest` tags are ignored safely, never selected.
  - `digest` mode pins a mutable tag's (`:latest`) manifest digest to
    `repo:tag@sha256:…` and redeploys when the digest moves (keel "force" parity).
  - a new `image` field on the Kubernetes target overrides the rendered
    manifest's container image so the bump reaches the workload. Enable on the
    daemon with `ROLLOPS_IMAGE_AUTOMATION=1` (+ registry creds for private). See
    `docs/image-automation.md`.
- **Containerized daemon + Kubernetes deploy.** A `Dockerfile` (pure-Go, embedded
  UI, kubectl+git on Alpine), `deploy/kubernetes/rollopsd.yaml` (namespace, SA,
  RBAC, watch ConfigMap, PVC, Deployment, Service), `cutover-patch.yaml`, and
  `docs/deploy-kubernetes.md` + `docs/keel-migration.md`.
- **Reliability/security fixes** surfaced dogfooding the live cutover:
  - image automation is best-effort — a scan/push failure no longer aborts the
    reconcile of that app.
  - the watcher logs per-tick outcomes (was silent); one unreachable repo is
    logged and skipped instead of crashing the whole daemon.
  - git tokens are redacted from error messages (an `http.extraheader` had leaked
    into a logged command on a clone failure).

## v0.15.0 - Dogfood Fixes (live k3s)

- **Full drift verification** (`verification: full`). The default shallow
  stamped-checksum marker misses out-of-band field edits that leave the marker
  intact (e.g. `kubectl set image`). Full mode additionally diffs live state
  against the desired manifest in `plan`, reporting any divergence as drift
  (`live drifted from desired …`). Found while dogfooding on a live k3s cluster.
- **Apply corrects drift even when the stamp matches.** `Target.Apply`
  short-circuited on a matching stamped checksum, so an out-of-band field edit
  (which preserves the annotation) was never reconciled. Apply now confirms with
  a live diff before skipping: matching stamp + empty diff = no-op; matching
  stamp + non-empty diff = re-apply. The GitOps self-heal path.
- `plugin install` pin hint no longer hardcodes `featureFlags:` — it now points
  at the matching spec block for the plugin's capability (featureFlags /
  trafficRouting / analysis).

## v0.14.0 - Bucket Sources + CloudWatch

- **Object-storage bucket source for the Kubernetes target** (`bucket` spec
  block) — the Flux `Bucket` source. Sync desired state from `s3://`
  (`aws s3 sync`) or `gs://` (`gsutil rsync`) to a temp dir, then render via
  `kubectl kustomize` (default) or a single `file`. Shares the render path with
  the `oci` source. See `docs/kubernetes-sources.md`.
- **CloudWatch metric provider** — `rollops-plugin-cloudwatch`, the second
  `metricprovider` plugin. Resolves a JSON CloudWatch metric query to a scalar
  via the `aws` CLI (`get-metric-statistics`); gates a canary on CloudWatch
  metrics. The marketplace now spans ten plugins across three capabilities.

## v0.13.0 - OCI Sources, CRD Health, Multi-Cluster

- **OCI artifact source for the Kubernetes target** (`oci` spec block) — the Flux
  `OCIRepository` model. Pull a non-Helm OCI artifact (a manifest bundle or
  kustomize tree) with `oras pull`, then render it via `kubectl kustomize`
  (default) or apply a single `file` verbatim. Desired state can now live in an
  OCI registry, not only a Git checkout.
  - OCI **Helm charts** (`helm.chart: oci://…`) and HTTP Helm repos were already
    supported by the Helm renderer; documented in `docs/kubernetes-sources.md`
    alongside the new artifact source.
- **CRD health assessment.** Health is no longer limited to rollout-able
  workloads. Any other kind (a CRD — cert-manager `Certificate`, Argo `Rollout`,
  Crossplane, …) is assessed from its `status.conditions` like Argo CD's health
  checks: healthy when `Ready`/`Available`/`Succeeded` is `True`, unhealthy (with
  reason + message) when `False`, progressing otherwise. `healthCondition` pins a
  custom condition type. Standard workloads still use `kubectl rollout status`.
- **Multi-cluster targeting.** A Kubernetes target can name its own `kubeconfig`
  file (alongside the existing `context`), so one daemon drives rollouts across
  many clusters — each with its own credentials — without a central cluster
  registry. Per-target reconcile / drift / health / rollback run independently;
  cross-cluster ordering uses `dependsOn`. See `docs/multi-cluster.md`.

## v0.12.0 - Pluggable Metric Providers

- **Metric-provider plugin capability** (`metricprovider`). Rollout analysis is
  no longer Prometheus-only: any metrics backend (Datadog, CloudWatch, a custom
  service) can drive the analysis gate as a sha256-pinned plugin declaring the
  `metricprovider` capability with a `query_metric` tool.
  - `pkg/plugin.ServeMetricProvider` + `MetricProvider` interface (`Query`).
  - `analysis.plugin` + `analysis.sha256` spec fields (schema + validation):
    when set, the engine launches the plugin per analysis run instead of the
    built-in Prometheus provider. `internal/metricplugin` host adapter;
    `WithMetricsProviderBuilder` seam.
  - Built-in Prometheus is unchanged. See `docs/metric-analysis.md`.

## v0.11.0 - Real Canary Traffic Routing

- **Traffic-router plugin capability** (`trafficrouter`). A weighted canary now
  shifts real network traffic, not just bakes: as the canary advances through
  its weight steps, Rollops drives a traffic-router plugin's `set_weight` tool
  to send that percentage of live traffic to the canary backend (the rest to
  stable) — the Argo Rollouts model, via the same sha256-pinned, safety-validated
  plugin mechanism as targets and feature flags.
  - `pkg/plugin.ServeTrafficRouter` + `TrafficRouter` interface (`SetWeight`).
  - New `trafficRouting` spec block (plugin/sha256/route/namespace/stableService/
    canaryService), schema + validation. Engine drives the router per canary step
    alongside feature flags; best-effort (audited, never aborts the deploy).
  - Composable with `featureFlags`: traffic routing shifts network traffic;
    feature flags shift application exposure. See `docs/traffic-routing.md`.

### Commercial Flag Providers

- Two more feature-flag provider plugins, covering the major commercial
  platforms, each in its own public repo and sha256-pinned in the registry:
  **launchdarkly** (environment fallthrough rollout, per-mille weights) and
  **split** (default-rule treatment buckets). Both pass `pkg/flagconformance`.
  The marketplace now spans seven providers — commercial (LaunchDarkly, Split),
  OSS (Unleash, GrowthBook, PostHog), Flagsmith, and the OpenFeature/flagd
  standard.

## v0.10.0 - Flag-Provider Conformance Suite

- `pkg/flagconformance` — a shared contract test every feature-flag provider
  plugin should pass, the analogue of `pkg/conformance` for targets. `Run`
  drives a provider through the canary contract: accepts the full 0–100 range
  (incl. boundaries), is idempotent across repeated applies, drives the disabled
  state, and honors context cancellation. Composable `Check*` functions too.

### More Marketplace Plugins

- Four new feature-flag provider plugins published to the marketplace registry,
  each in its own public repo, each sha256-pinned: **unleash** (flexibleRollout
  percentage), **posthog** (flag rollout percentage), **growthbook** (rollout
  rule coverage), and **openfeature** (flagd fractional targeting). Install any
  with `rollops plugin install <name>`.

### Plugin Update

- `rollops plugin update` — compares installed plugins against the marketplace
  registry and reports which are `up to date`, `outdated (old -> new)`, or
  `unknown (not from this registry)`. Each installed binary is identified by
  matching its sha256 to a published artifact, so a plugin renamed at install
  time is still recognised. Dry-run by default; `--apply` upgrades outdated
  plugins in place, running the same sha256-pin and cosign checks as a fresh
  install and printing the new pin. An optional name limits it to one plugin.
- Internal: install and update share one `resolveAndInstall` path, so both
  enforce identical pin + signature verification.

## v0.9.0 - Plugin Lifecycle + Automatic Signature Verification

- `rollops plugin info <name>` — prints full registry detail for one plugin:
  every published version with its per-platform artifacts and sha256 pins, plus
  cosign identity when the release is signed. Inspect before installing.
- `rollops plugin list` — lists installed plugins in the plugin directory with
  the sha256 each pins to (offline; matches what `install` printed). Recovers a
  pin for a spec without re-downloading. `--dir` overrides the directory.
- **Automatic cosign verification for marketplace installs.** When the registry
  declares a cosign identity for a release and the artifact carries signature
  material (a sigstore `bundle`, or detached `signature` + `certificate`),
  `plugin install <name>` now verifies the keyless signature automatically —
  the index's identity/issuer is the expected signer — before placing the
  binary. No flags required; a failed verification blocks the install. Manual
  `--cosign-*` flags still take precedence. A signed install now enforces both
  the sha256 pin and the publisher signature.

## v0.8.0 - Plugin Marketplace

- **Plugin marketplace.** A curated, version-controlled registry
  (`registry/plugins.json`) maps a plugin name to its published releases —
  per-platform download URLs, each with a sha256 pin, plus optional cosign
  identity. No service to run; the index is reviewed in Git.
  - `rollops plugin search [query]` lists published plugins, matching on name,
    description, or capability.
  - `rollops plugin install <name>` resolves the name to the current OS/arch
    artifact, downloads it, and enforces the registry's sha256 pin (a mismatch
    is rejected, never installed). `--version` pins a release; `--registry` /
    `ROLLOPS_PLUGIN_REGISTRY` override the index. Path and `https://` installs
    are unchanged.

## v0.7.0 - Plugin Install + Release Automation

- Release automation: a tag push (`v*`) now builds the cross-platform archives,
  checksums, and GitHub release via GoReleaser, replacing the manual flow. The
  release job rebuilds the embedded UI bundle and fails if it is stale.
- `rollops plugin install <path|https-url>`: fetches a plugin binary, optionally
  cosign-verifies it (`--cosign-key` or keyless `--cosign-identity/-issuer` with
  `--signature/--certificate/--bundle`), installs it into the plugin directory,
  and prints the sha256 to pin. Signature verified at install; sha256 pin
  enforced at launch.

## v0.6.0 - Manifest-Capability Plugins + Feature Flags

- **Manifest-capability plugin architecture** (nox-style). The typed
  `TargetPlugin` gRPC service is replaced by one generic `Plugin` service
  (`GetManifest` + `InvokeTool`). A plugin declares capabilities (named tool
  groups) and safety requirements (network hosts, file paths, env vars, risk
  class) in a manifest the host validates against a safety policy before
  invoking — capability-scoped trust instead of full daemon trust. New plugin
  kinds are new capabilities, not new services. **Breaking** vs the v0.5.0
  plugin protocol (pre-1.0, no external plugins yet).
  - `pkg/plugin` SDK: `NewManifest`/`NewServer`/`Serve`, plus typed wrappers
    `ServeTarget` (target capability) and `ServeFlagProvider` (featureflag
    capability). The host runtime moved to `internal/pluginhost`.
- **Feature-flag plugins** — the first new capability. A `featureFlags` spec
  block couples a rollout to a feature-flag provider plugin: the flag's rollout
  percentage tracks the canary traffic weight per step and/or settles at 100%
  on promote (`when: step | promote | both`). Best-effort; provider failures are
  audited, never abort the deploy. See `docs/feature-flags.md`.

## v0.5.1 - Dogfood Fixes + Hardening

- Drift is now asserted after a rollback too: the rolled-back-to manifest is
  the live baseline, so out-of-band changes after a rollback are flagged
  (previously only promoted targets were checked).
- Console banners distinguish failure modes: unauthorized (401/403, flagged
  immediately), live updates lost with last known state shown, and nothing
  loaded yet. The UI is served with `Cache-Control: no-cache` so an upgraded
  daemon never drives a stale cached bundle.
- Phase classification is centralized on `rollout.Phase` (`Settled`/`Active`/
  `Degraded` methods); drift reporting reads every target's observed
  fingerprint in one query instead of one per target.
- Plugin teardown hardening: plugins run in their own process group and are
  swept on close so forked children leave no orphans; plugin stderr is
  line-tagged and size-capped before reaching the daemon log; the handshake
  scanner has a bounded buffer.

## v0.5.0 - Target Plugin Runtime

- Target plugin process lifecycle: the new `plugin` target kind launches a
  sha256-pinned third-party plugin binary as a subprocess per engine
  operation — handshake on stdout, gRPC over a private unix socket, teardown
  via stdin close — and `pkg/plugin.Serve` is the public authoring toolkit
  (implement `pkg/target.Target`, call `Serve`). Unpinned or tampered
  binaries refuse to launch. The engine now releases targets holding runtime
  resources after every operation.

## v0.4.0 - Live Progressive Step Progress

- Live progressive step progress: the engine persists each health-gated
  step (index/total/weight, sqlite migration 0002) with a timeline note;
  the console shows a step bar on the target detail and a mini step
  indicator in the applications table while a rollout deploys.
- Step progress parity across surfaces: the gRPC StatusResponse carries
  the step fields and `rollops status` prints "steps 2/4 (50%)" in both
  one-shot and daemon mode.

## v0.3.0 - Console: Risk + Agent Attribution

- Console: real decisionkit risk scores in the apps table and detail view,
  agent/human/CI actor attribution icons, relative timestamps, clickable
  status facets, diff colouring, in-app rollback confirmation, keyboard
  shortcuts ("/" filter, Escape), attention count in the tab title, hidden-tab
  polling pause, and a stale-data banner.

## v0.2.0 - Email Notifications

- **Breaking:** replaced the Telegram notifier with email. Mail goes out
  either through a [briefkasten](https://github.com/klarlabs-studio/briefkasten)
  outbox (`ROLLOPS_BRIEFKASTEN_URL/TO/TOKEN` — durable, queued, retried via
  the `email.send` MCP tool) or direct SMTP (`ROLLOPS_SMTP_ADDR/FROM/TO` with
  optional `USER/PASS` PLAIN auth and STARTTLS). `ROLLOPS_TELEGRAM_*` is gone.
- Added `notify: ok|fail|skipped` check to `rollops doctor`: sends a test
  event to every configured notification channel so a bad SMTP server or
  webhook URL fails loudly at setup instead of being dropped at runtime.
- Added `docs/notifications.md` covering briefkasten, direct SMTP, and
  HMAC-signed webhook setup, event kinds, and best-effort delivery semantics.

## v0.1.0 - MVP OSS Core

- Implemented Rollops core engine: plan, apply, verify, promote, rollback,
  observe, schedule, approval gates, target locks, and structured plan/diff.
- Added infrastructure-agnostic targets for SSH, FTP, Kubernetes, and a hardened
  target plugin adapter with shared conformance tests.
- Added SQLite runtime store, Git watch-loop reconciliation, drift detection,
  progressive delivery, and observability-free rollback.
- Added trust surface: secrets provider, audit redaction, RBAC, agent guardrails,
  artifact verification, and authenticated CLI/HTTP/gRPC/MCP/UI interfaces.
- Added release polish: `doctor`, rollback across all operator surfaces, first-run
  docs, systemd packaging, example validation, RBAC docs, plugin docs, dashboard
  attention queue, Argo-like operator UI, `make release-check`, and release
  archives with checksums.
- Promoted metric-based rollout analysis to a stable optional Phase 2 feature,
  with config validation, Prometheus provider support, and UI timeline history
  notes for analysis pass/fail outcomes.
- Added optional historical risk scoring from recent target rollback history,
  including schema validation, CEL variables, and release docs.
- Added optional database rollback hooks for auto-rollback, with command
  validation, history notes, CLI status visibility, and UI timeline surfacing.
- Added SQLite-backed runtime leases for multi-instance coordination, covering
  shared target locks and reconcile leader election.
- Added optional OIDC-style bearer authentication and external group-to-RBAC
  mapping for API and UI deployments.
- Added image update policy validation and Git YAML writeback helpers for
  desired-state image automation.
- Added studio boundary and fleet dashboard contracts, plus optional feature
  flag and governance integration hooks.
- Renamed product surface cleanly to Rollops.
