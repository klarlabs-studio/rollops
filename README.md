<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/rollops-lockup-dark.svg">
    <img alt="RollOps" src="docs/brand/rollops-lockup-light.svg" width="300">
  </picture>
</h1>

Rollops is an open-source control plane for shipping software. Register an
immutable artifact, create a release, and move it through environments with
reviewed plans, verification, promotion, and rollback.

Run the CLI in-process with SQLite or connect it to the daemon over gRPC.
The daemon exposes HTTP, gRPC, MCP, and a web console. Kubernetes, SSH, FTP,
and plugins use the [Target SDK v1](docs/target-plugins.md). The embedded
MCP server uses `go.klarlabs.de/mcp`.

## Get started

Download the CLI and daemon from the [latest stable release](https://github.com/klarlabs-studio/rollops/releases/latest).
For a local walkthrough, [deploy your first v1 release](docs/first-run.md) to
a disposable Kubernetes cluster. The guide builds the CLI from source,
registers a digest-pinned artifact, reviews the deployment plan, and verifies
the release before promotion.

- [Install the daemon on a VPS](docs/deploy-systemd.md) or [on Kubernetes](docs/deploy-kubernetes.md).
- [Use the v1 CLI, API, MCP, or GitOps workflow](docs/api-v1.md).
- [Upgrade an existing deployment to v1](docs/upgrade-v1.md).
- [See what shipped and read the production cutover results](docs/v1-release.md).
- [Explore the architecture](docs/architecture/rollops-next.md).

### Release notices

On Linux and macOS, `rollops version` and `rollops doctor` check for a newer
stable release when run in a terminal outside CI. Development and prerelease
builds skip the check. The CLI asks only
`https://api.github.com/repos/klarlabs-studio/rollops/releases/latest`, with a
generic User-Agent and no token, installed version, or project details.
It waits at most two seconds and keeps the result in
`~/.rollops/release-check.json`. Failed attempts also count toward the
one-request-per-24-hours limit.

A newer version appears on stderr. With `--output json`, the result is in
`update_check`, with status `update_available`, `up_to_date`, or `not_checked`.
The check never downloads release files or installs anything.

To turn it off, set `updateCheck: false` in your user settings at
`~/.rollops/config.yaml`, alongside the `~/.rollops/plugins` directory, or set
`ROLLOPS_UPDATE_CHECK=off` in your environment.

## What v1 brings

- Releases bind a source revision to digest-pinned artifacts so the same build can move between environments.
- Approvals cover an exact plan. Verification gates promotion, and reviewed rollback can restore a verified baseline.
- GitOps declarations name the desired release. The daemon, dashboard, CLI, HTTP, gRPC, and MCP share deployment policy and history.
- Built-in deployment targets use Target SDK v1, and target plugins use the `target/1` protocol.

## Development

```sh
make all            # fmt-check, vet, tests, and Go binaries
make ui-typecheck   # TypeScript console type check
make ui-build       # rebuild embedded internal/ui/assets/app.js
make examples-check # validate all shipped rollout examples
make package-check  # validate release packaging helpers
make dist           # build release archives + checksums
make release-check  # full local release gate, including dist verification
make integration    # live SSH/FTP tests; K8s/Vault/cosign skip if absent
```

## VPS / systemd

The lean deployment path is a single `rollopsd` process with SQLite state:

```sh
make package-check
sudo scripts/install-systemd.sh
```

See `docs/deploy-systemd.md` for the unit, env file, and first-start checklist.
See [v1 MCP tools](docs/api-v1.md#mcp) for operating deployments as a named agent.
See `docs/security-rbac.md` for the bootstrap roles and permission taxonomy.
See [`docs/threat-model/delivery-chain.md`](docs/threat-model/delivery-chain.md) for the threat model of the whole delivery chain, from session to production.
See `docs/tls.md` for native TLS 1.3 + mTLS (zero-trust transport, cert-manager, client certs).
See `docs/oidc-auth.md` for OIDC bearer auth and external group-to-RBAC mapping.
See `docs/target-plugins.md` for the plugin architecture (manifest, capabilities, safety policy).
See `docs/kubernetes-sources.md` for the Kubernetes manifest sources (`manifestFrom` referenced path/kustomize/helm, plus the flat helm/kustomize/oci/bucket keys).
See [reviewed Kubernetes pruning](docs/prune-and-reap.md) for resource removal during promotion.
See `docs/feature-flags.md` for coupling a rollout to a feature-flag plugin.
See `docs/image-automation.md` for image update policy and Git writeback.
See `docs/studio-boundary.md` for the OSS/studio product boundary.
See `docs/optional-integrations.md` for feature flag and governance seams.
See `docs/notifications.md` for email (briefkasten/SMTP) and webhook notifications.
See `docs/external-governance.md` for requiring an external governor's approval before an apply (opt-in, fail-closed).
See `docs/multi-instance.md` for Store-backed target leases and reconcile
leader election.
See `docs/database-rollback.md` for optional database rollback hooks.
See `docs/risk-history.md` for the optional historical risk signal.
See `docs/metric-analysis.md` for the optional Prometheus/CEL post-deploy gate.
See `docs/release-checklist.md` before tagging an OSS release.

## License

The OSS core is [Apache-2.0](LICENSE)-licensed — single-tenant, self-hosted (engine,
CLI, MCP, targets, progressive delivery, drift, rollback, YAML/CEL, Git
multi-tenancy, risk scoring). Managed multi-customer orchestration is the
studio/commercial layer (open-core).

Copyright 2026 Felix Geelhaar. Releases published under the MIT licence keep it.
