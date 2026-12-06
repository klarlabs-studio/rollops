# Upgrade to RollOps v1

Get the v1 CLI and daemon from the
[stable release](https://github.com/klarlabs-studio/rollops/releases/latest).
Keep the previous binary and a pre-upgrade SQLite backup available until the
cutover is verified.

1. **Drain existing work.** Run `rollops migrate state /path/to/rollops.db` to
   inventory unfinished rollouts and queued schedules. Settle them with the
   previous release, stop that daemon from admitting work, then take and inspect
   a [SQLite backup](sqlite-backup.md). Check that the final snapshot reports
   `execution_ready: true` before opening it with v1.
2. **Preview each configuration.** Run
   [`rollops migrate config`](api-v1.md#preview-a-legacy-config-migration) with
   the running release's source revision, version, and digest-pinned artifact.
   Review the preview for migration gaps and resolve them before enabling v1
   execution. For Kubernetes manifests, pin both regular and init-container
   images. When adopting a running workload, use the digest of the image
   already running. Preflight the manifests under the daemon's Kubernetes
   identity and confirm which supporting resources the release will manage.
3. **Record the baseline.** Register the project, environment, artifact, and
   release. Plan and review the current release against the live target, then
   apply, verify, and promote it. That promotion establishes the
   [v1 rollback baseline](api-v1.md#establish-a-rollback-baseline-before-changing-the-workload).
4. **Turn on GitOps in stages.** Commit a `DesiredRelease` declaration pointing
   at the promoted release. Configure a watch with explicit catalog environment
   IDs and deploy initially in `detect` or `alert` mode as appropriate.
   Check the watch and target status before enabling `reconcile` for workloads
   RollOps should repair automatically. See the [v1 GitOps configuration](api-v1.md#watch-a-v1-release-for-drift).
5. **Verify the cutover.** Check `rollops doctor`, the target's readiness and
   image digests, the deployment timeline, and a complete reconcile pass.
   Confirm that the expected repositories loaded and their results are in sync.

For a new installation, start with the [first release walkthrough](first-run.md).
