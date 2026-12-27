# Reviewed Kubernetes pruning

Enable `prune: true` in the v1 Kubernetes target binding to remove supported
objects that appeared in the previous promoted release and were removed from
the newly reviewed release. Stage and verify the replacement release before
promotion. The reviewed operations pin the objects' namespace, identity, and
ownership. If any object changes before promotion, review a fresh plan.

Deleting a `DesiredRelease` file stops reconciliation of that declaration
and leaves the live resources in place. In a RolloutConfig conversion, an
enabled `reapOnDelete` setting appears as a migration loss. Disable it before
converting the configuration.

For an owned manifest or Helm deployment on a registered Kubernetes namespace,
use `rollops retire plan <deployment-id>` to review the running workload and its
inventory. Have another operator approve the exact plan hash, then run
`rollops retire apply <plan-id> --plan-hash <hash>`. Rollops retains persistent
volume claims and records a receipt after confirming the workload is removed.

To stop managing a target without deleting anything, relinquish it instead:
`rollops relinquish plan <deployment-id>`, approved like a retirement, then
`rollops relinquish apply <plan-id> --plan-hash <hash>`. Nothing on the
target changes.

See the [v1 API guide](api-v1.md#reviewed-workload-retirement) for permissions,
replacement reviews, relinquishing, and recovery.
