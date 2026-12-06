# RollOps v1.0.0

RollOps v1.0.0 is the first stable release of the open-source software
delivery control plane. It shipped on December 6, 2026.
[Downloads and changelog](https://github.com/klarlabs-studio/rollops/releases/tag/v1.0.0)

## Delivery changes

- A release records the source revision and artifact digests. The same
  immutable release can be deployed to multiple environments.
- The deployment plan records the operations and policy decisions. Approval
  binds to the plan hash. Verification gates promotion. When the live state
  matches a previously promoted v1 release, a new plan can include a
  reviewed rollback to that baseline.
- The CLI, HTTP, gRPC, MCP, dashboard, and GitOps reconciler share the typed
  deployment services. GitOps watches point at registered desired releases.
  Built-in targets implement Target SDK v1 and target plugins speak `target/1`.

See the [v1 workflow](api-v1.md), the [cutover ADR](adr/0008-first-v1-cutover.md),
and the [upgrade guide](upgrade-v1.md).

## Production cutover on December 6, 2026

| Measure | Observed outcome |
| --- | --- |
| GitOps watches | 12 migrated, 13 of 13 loaded including the website pilot |
| Kubernetes workloads | 37 across 11 namespaces passed admission preflight and were promoted through v1 |
| Readiness and image match | 37 of 37 ready before and after cutover, with all 37 matching their registered v1 image baselines afterward |
| Digest coverage | 21 previously tag-only references pinned across 20 workloads, bringing the migrated workloads to 51 of 51 regular and init-container references pinned |
| First two full v1 reconciliation passes | 76 in-sync evaluations, zero drift and zero errors |

Prometheus recorded a mean **148.8 seconds per full-fleet pass** over 837
v0.34.15 passes before cutover, and **73.2 seconds** over the first two
full v1.0.0 passes. The daemon recorded about 76 evaluations per pass before
cutover and 38 per pass afterward. These figures describe the fleet
reconciliation loop with its changed evaluation count. Deployment duration,
change failure rate, and rollback recovery time require separate production
measurements.
