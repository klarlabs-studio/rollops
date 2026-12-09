# Release Checklist

Use this before tagging an OSS release.

## Local Gate

```sh
(cd internal/ui/web && npm ci)
make release-check
```

This runs:

- UI TypeScript typecheck.
- UI bundle rebuild.
- Example config validation.
- Systemd/package helper validation.
- Cross-platform release archive generation and checksum verification.
- Go formatting check, vet, tests, and binary build.

The build injects git-derived version metadata into `bin/rollops version` and
`bin/rollopsd version`.

`make dist` writes `dist/rollops_<version>_<os>_<arch>.tar.gz` archives and
`dist/checksums.txt`. Each archive contains both binaries plus README,
changelog, the v1 guides and protobuf contracts, a v1 GitOps example, and
systemd install assets.

## Optional Live Gate

```sh
make integration
```

The integration harness exercises live SSH and FTP targets and skips optional
Kubernetes, Vault, and cosign checks when their local infrastructure is absent.

The Kubernetes and dogfood tests create and delete namespaces. They run only
against the context named in `ROLLOPS_IT_KUBE_CONTEXT` and skip when it is
unset; kubectl's current context is never used. Name a disposable cluster, and
keep production contexts out of the kubeconfig the checklist runs under:

```sh
export KUBECONFIG="$(mktemp)"
minikube start -p rollops-it
ROLLOPS_IT_KUBE_CONTEXT=rollops-it make integration
```

## Manual Smoke

Run the [v1 first-run guide](first-run.md) against a disposable Kubernetes
cluster. Verify the deployment and its timeline. Start the daemon with
`make run-daemon` using the rehearsal database. Open `/ui`, check the dashboard
attention queue, and run the daemon-mode `doctor` probe below.

```sh
ROLLOPS_DAEMON=127.0.0.1:8090 ROLLOPS_TOKEN=devtoken bin/rollops doctor
```

## Before Tagging

- For the first stable v1 tag, verify the transport, GitOps, target, and
  upgrade rehearsals in [ADR-0008](adr/0008-first-v1-cutover.md).
- Confirm `README.md` quickstart matches the shipped binaries and env names.
- Confirm `CHANGELOG.md` describes the release.
- Confirm `dist/checksums.txt` verifies with `cd dist && shasum -a 256 -c checksums.txt`.
- Confirm `docs/first-run.md`, `docs/deploy-systemd.md`,
  `docs/security-rbac.md`, `docs/oidc-auth.md`,
  `docs/target-plugins.md`, `docs/image-automation.md`,
  `docs/studio-boundary.md`, `docs/optional-integrations.md`,
  `docs/multi-instance.md`,
  `docs/database-rollback.md`, `docs/risk-history.md`, and
  `docs/metric-analysis.md` still match behavior.
