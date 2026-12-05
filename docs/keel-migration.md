# Migrate from Keel to Rollops

1. Register the live Kubernetes workload as a v1 environment target. Use the
   current manifest and register the exact image digest as a catalog artifact.
   Create a release for that artifact in the environment's project.
2. Commit a `DesiredRelease` JSON file declaring that release. Set the watch's
   `catalogEnvironmentId` and file path in `ROLLOPS_WATCH`. Start in
   `catalogMode: alert` and check for drift before enabling changes.
3. Disable Keel for the workload, and enable `catalogMode: reconcile`. Grant the
   watch identity scoped permissions and verify that the workload stays healthy.
4. Enable image automation and have CI register each new immutable release.
   For an existing mutable tag, use `imagePolicy.mode: digest` with an explicit
   `tag`. For stable version tags, choose `patch`, `minor`, or `major` from a
   versioned catalog release. The watch updates the declared release ID in Git.

Use [v1 GitOps configuration](api-v1.md#watch-a-v1-release-for-drift) for
environment permissions, and [v1 image automation](image-automation.md#v1-desiredrelease-watches)
for registry access and protected-branch writeback.
