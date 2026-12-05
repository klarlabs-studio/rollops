# Reviewed Kubernetes pruning

Enable `prune: true` in the v1 Kubernetes target binding to remove supported
objects that appeared in the previous promoted release and were removed from
the newly reviewed release. Stage and verify the replacement release before
promotion. The reviewed operations pin the objects' namespace, identity, and
ownership. If any object changes before promotion, review a fresh plan.

Deleting a `DesiredRelease` file stops reconciliation of that declaration
and leaves the live resources in place. In a RolloutConfig conversion, an
enabled `reapOnDelete` setting appears as a migration loss. Plan any required
service retirement separately from removing the watch.

See the [v1 API guide](api-v1.md) for target binding and plan configuration.
