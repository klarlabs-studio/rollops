# Deploy rollopsd on Kubernetes

Run the Rollops daemon in-cluster: it reconciles watched Git repos on an
interval, serves the UI/REST API, and drives rollouts through its
ServiceAccount. This is the GitOps deployment (the systemd path is in
`docs/deploy-systemd.md`).

Upgrading an existing installation? Follow the [v1 upgrade guide](upgrade-v1.md).

## Image

`ghcr.io/klarlabs-studio/rollopsd` — a pure-Go build (the UI is embedded) on a
minimal Alpine base carrying `kubectl` and `git`, which the Kubernetes target,
traffic-router plugin, and reconciler shell out to. Build it yourself with the
repo `Dockerfile`:

```sh
version=$(git describe --tags --always)
image="my-registry/rollopsd:$version"
docker build --build-arg VERSION="$version" -t "$image" .
docker push "$image"
```

kubectl works with API servers one minor version older or newer than itself,
so the bundled kubectl sets the clusters the image can drive. Since v1.3.0 it
is kubectl 1.37, which supports API servers 1.36 to 1.38 (v1.2.x carried 1.31:
1.30 to 1.32). For another cluster version, build with `KUBECTL_VERSION`,
`KUBECTL_SHA256_AMD64` and `KUBECTL_SHA256_ARM64` set as build arguments, from
that release's published `kubectl.sha256` files.

## Manifests

The install is two files, split along the line of what the daemon may apply to
itself:

- **`deploy/kubernetes/rollopsd-infra.yaml`** — bootstrap: namespace, TLS
  material (cert-manager ClusterIssuer/Issuer/Certificates), ServiceAccount,
  ClusterRole/Binding, PVC, and Service. Applied by a human, once. RBAC grants
  apply/observe on workloads, patch on Gateway API `HTTPRoute`s, and read on
  CRDs (for `status.conditions` health). It is cluster-scoped for simplicity;
  narrow it to per-namespace Roles in stricter setups.
- **`deploy/kubernetes/rollopsd-deployment.yaml`** — the Deployment alone, and
  the only object rollops manages for itself (see *Self-management* below).

The split is not cosmetic. The daemon's ServiceAccount cannot get cert-manager
`ClusterIssuers`, and it must not be able to rewrite the ClusterRole that grants
it everything else — a workload that can widen its own permissions has none.
While the self-managed manifest was the full install file, every reconcile was
refused at the server-side dry run and **nothing was applied**:

```
clusterissuers.cert-manager.io "rollopsd-selfsigned" is forbidden: User
"system:serviceaccount:rollops-system:rollopsd" cannot get resource
"clusterissuers" in API group "cert-manager.io" at the cluster scope
```

The watch ConfigMap maps a Git file to a registered v1 environment. Commit a
[`DesiredRelease` JSON file](../examples/v1/desired-release.example.json)
with the exact catalog release ID before enabling
the watch. For a private repository, mount Git credentials from a Secret.

```json
[
  {
    "name": "checkout",
    "url": "https://github.com/acme/checkout",
    "branch": "main",
    "path": ".rollops/release.json",
    "catalogEnvironmentId": "<registered environment ID>",
    "catalogMode": "alert",
    "tokenFile": "/etc/rollops/git/token"
  }
]
```

`ROLLOPS_WATCH` points at the mounted `watch.json`.
`ROLLOPS_RECONCILE_INTERVAL` sets the poll cadence. The console's **Sync now**
action triggers a tick. Use `catalogBatch` with explicit environment IDs for
multiple applications in one repository. See the [GitOps configuration
guide](api-v1.md#watch-a-v1-release-for-drift) and [Git auth guide](git-auth.md).

### Self-management

To manage Rollops with Rollops, register a Kubernetes environment for
`rollops-system/deployment/rollopsd`, create a release for the pinned daemon
image, and configure a v1 watch for its declaration. Use the deployment manifest in
`deploy/kubernetes/rollopsd-deployment.yaml` to bootstrap access before
enabling the watch. Check the client and daemon versions with `rollops doctor`
after upgrading.

## Apply

Set `image` to the v1 daemon image you built above or to the published image
for your v1 release, preferably by digest. The repository's Deployment pin is
used for Rollops self-management.

```sh
kubectl apply -f deploy/kubernetes/rollopsd-infra.yaml
kubectl set image --local -f deploy/kubernetes/rollopsd-deployment.yaml \
  "rollopsd=${image:?set image to the selected v1 daemon image}" -o yaml | kubectl apply -f -
kubectl -n rollops-system rollout status deploy/rollopsd
kubectl -n rollops-system port-forward svc/rollopsd 8080:80   # open http://localhost:8080
```

`/readyz` checks that the SQLite store is readable and returns HTTP 503
when the check fails. `/livez` checks for process-slot headroom. It lets
Kubernetes restart a pod whose cgroup has exhausted its PID allowance.

### Room on the data volume

Before an update that migrates the schema, rollopsd copies the store beside
it on the data volume, and it keeps 3 such copies: the oldest of the upgrade
under way and the two newest. At the next such update the volume holds the
store and three kept copies, and needs room for one more copy and the
migration's growth before one is removed: size it for about six times the
store and its `-wal` file. The copy and the migration run before rollopsd
answers `/livez`, so they count towards the startup probe's 5 minutes
(`failureThreshold: 30` × `periodSeconds: 10`); with a large store, raise
`failureThreshold` before the update. A backup job that copies the whole
volume carries the copies too. They are mode `0600`, so a job running as
another user than rollopsd (uid 10001) cannot read them.

### Recover a corrupt SQLite store

At startup, rollopsd checks database integrity before applying migrations or
starting reconciliation. If startup reports an integrity error, stop all
processes that use the database. Preserve the database and any `-wal` and
`-shm` files together before attempting recovery.

For a single writer, set `ROLLOPS_SQLITE_RECOVERY=stage` to attempt salvage
at startup when SQLite reports structural corruption. Enable it only when the
daemon has exclusive use of this store. The daemon copies the database and
any WAL to a private directory on the same volume and uses the SQLite CLI to
salvage them. The container includes the CLI. For a native install, make a
`sqlite3` 3.50 or newer with `.recover` and `-safe` support available on
`PATH`. Older versions can emit recovery SQL that fails to restore the
autoincrementing history table.

A candidate is published as `<ROLLOPS_DB>.recovered` after SQLite integrity
and foreign-key checks and checks for the core Rollops state tables. Startup
reports the candidate path and exits so an operator can review the recovered
state. Subsequent startups preserve an existing candidate. Move it aside
before requesting another attempt. The private workspace needs room for the
source copy, recovery SQL, and candidate.

Prefer [restoring a known-good backup](sqlite-backup.md). If one is unavailable, work from a copy
of the preserved files in a private directory when no staged candidate is available. Use a SQLite CLI with
`.recover` support and import the output into a fresh database.

```sh
umask 077
sqlite3 -bail copy.db '.recover --ignore-freelist' > recovered.sql
sqlite3 -bail recovered.db < recovered.sql
sqlite3 -bail recovered.db 'PRAGMA integrity_check; PRAGMA foreign_key_check;'
```

Check for an `ok` result and no foreign-key violations. Review the recovered
rollout, history, and target-state records against the previous store and
deployment history. Review any `lost_and_found` rows before putting the
database into service. A structurally valid result can still contain missing
or changed data. With all writers stopped, move the old database and sidecars
aside together, install the validated replacement at `ROLLOPS_DB` with the
daemon's file ownership and permissions, then restart and verify `/readyz` and
reconciliation. [SQLite recovery documentation](https://www.sqlite.org/recovery.html)

## Configuration (env)

| Env | Default | Purpose |
|-----|---------|---------|
| `ROLLOPS_DB` | `rollops.db` | sqlite path (mount a PVC) |
| `ROLLOPS_SQLITE_RECOVERY` | — | Set to `stage` to salvage a corrupt store at startup for operator review. Single-writer stores only. |
| `ROLLOPS_MIGRATION_BACKUP_DIR` | the store's folder | Folder for the copy written before a schema migration; must exist on persistent storage. See [the copy before a schema migration](sqlite-backup.md#the-copy-before-a-schema-migration). |
| `ROLLOPS_MIGRATION_BACKUP` | — | `off` migrates without that copy, on purpose. Any other value stops the start. |
| `ROLLOPS_ADDR` | `:8080` | UI/REST listen address |
| `ROLLOPS_WATCH` | — | path to the watch JSON |
| `ROLLOPS_RECONCILE_INTERVAL` | — | reconcile cadence (e.g. `60s`) |
| `ROLLOPS_ADMIN_TOKEN` | — | bearer token for the REST/gRPC API |
| `ROLLOPS_UI_PASSWORD` | — | UI login password |
| `ROLLOPS_GRPC_ADDR` | — | optional gRPC listen address |
| `ROLLOPS_MCP_ADDR` | — | optional MCP (agent) listen address |
| `ROLLOPS_MCP_TOKENS_FILE` | — | path to a JSON `{token: agent-name}` map for per-caller MCP bearer auth; **preferred** — see [MCP tokens](mcp-tokens.md) |
| `ROLLOPS_MCP_TOKENS` | — | the same JSON inline; ignored when `ROLLOPS_MCP_TOKENS_FILE` is set. MCP is fail-closed: no tokens, no callers |
| `ROLLOPS_ALLOWED_ENV` | — | extra env vars a config-sourced command (smoke test, database hook) may inherit — see [command confinement](command-confinement.md) |
| `ROLLOPS_ALLOWED_COMMANDS` | — | command allowlist for config-sourced commands (opt-in) |
| `ROLLOPS_ALLOWED_NAMESPACES` | — | Kubernetes namespace allowlist (opt-in) |
| `ROLLOPS_CONFINE_TARGET_CLUSTER` | — | ignore repo-supplied kubeconfig/context (opt-in) |
