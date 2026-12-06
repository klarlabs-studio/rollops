# Traffic routing

Configure [reviewed Gateway traffic](api-v1.md#reviewed-gateway-traffic) on a
v1 environment target to shift live traffic between stable and candidate
Services. A canary shifts traffic during its steps. A blue-green deployment
changes exposure at promotion.

Rollops reviews the HTTPRoute and workload together, applies the weights
with a revision check, and can restore the reviewed baseline on rollback.
A concurrent edit or a route layout outside the reviewed binding blocks
the operation. The Gateway API integration is built into Rollops.

## Migrate an existing route

Run `rollops migrate config <file>` for a RolloutConfig that uses
`spec.trafficRouting.provider: gateway`. The route must be in the same
namespace and Kubernetes context as the workload. Check the preview for a
`gatewayTraffic` target binding before creating a reviewed deployment.

If your configuration uses the old `gatewayapi` plugin for an HTTPRoute,
confirm the route and Services share the workload namespace and context.
Replace the plugin and SHA-256 fields with `provider: gateway`, then run the
migration. Other router plugins are reported as migration losses. Review the
network topology before mapping such a deployment onto a Gateway API route.

If you need to recover an older rollout that used an unreviewed route,
inspect the HTTPRoute before restoring its traffic weights. Rollops reports
when workload rollback also needs this separate traffic recovery.
