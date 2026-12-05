# Multi-Cluster

One Rollops daemon can drive rollouts across many Kubernetes clusters. There is
no central cluster registry to operate: each target selects its cluster through
standard kubectl credentials, so multi-cluster is just per-target configuration.


## Reviewed v1 cluster bindings

For a catalog environment, set the Kubernetes target's literal
`config.cluster` to an alias in the operator's `ROLLOPS_CLUSTERS` file.

```yaml
clusters:
  - name: west
    kubeconfig: /etc/rollops/clusters/west.kubeconfig
    context: west
    namespaceUIDs:
      checkout: 94699a4f-2ad4-43c6-bc87-87ff28360ab6
```

Record the namespace UID from the intended cluster.

```sh
kubectl --kubeconfig /etc/rollops/clusters/west.kubeconfig --context west \
  get namespace checkout -o 'jsonpath={.metadata.uid}'
```

The operator file and credential configuration belong on the CLI or daemon
host. Keep them outside watched repositories. The target binding contains the
alias and namespace. The plan and stored deployment pin the selected namespace
UID. Access requires permission to read that exact namespace and the existing
workload permissions. A recreated namespace or a changed registry identity
requires a new plan. Rollback uses a snapshot for the same destination.

The same destination applies to inline images, manifest bundles, Helm packages,
and reviewed Gateway routes. `ROLLOPS_CONFINE_TARGET_CLUSTER` limits the host
to ambient cluster credentials and rejects named cluster bindings.

`rollops migrate config` translates explicit `context` and `kubeconfig`
settings when exactly one registration matches those coordinates and permits the
workload namespace. A reviewed Gateway route must use the same coordinates.
The migration emits the alias and keeps the original credential path and
context on the host. A binding without a cluster alias uses ambient Kubernetes
credentials.

## Selecting a cluster per target

A Kubernetes target picks its cluster with `context` (a kubeconfig context) and,
optionally, `kubeconfig` (a credentials file specific to that cluster):

```yaml
# team-a/prod-east.yaml
spec:
  target:
    kind: kubernetes
    ref: team-a/prod-east/api
    spec:
      kubeconfig: /etc/rollops/clusters/prod-east.kubeconfig
      context: prod-east
      namespace: web
      resource: deployment/api
```

```yaml
# team-a/prod-eu.yaml
spec:
  target:
    kind: kubernetes
    ref: team-a/prod-eu/api
    spec:
      kubeconfig: /etc/rollops/clusters/prod-eu.kubeconfig
      context: prod-eu
      namespace: web
      resource: deployment/api
```

- `kubeconfig` lets a cluster's credentials live in its own file (a mounted
  secret per cluster), so the daemon manages clusters it has no ambient access
  to. Omit it to use the ambient `KUBECONFIG` / in-cluster config.
- `context` selects a context within whichever kubeconfig applies.

Each target's reconcile, drift detection, progressive steps, health gates, and
rollback run independently against its own cluster. Cross-cluster (and
in-repo) ordering: if B `dependsOn` A, reconcile skips B this tick until A is
promoted. The watcher logs the dependency and exports
`rollops_reconcile_total{result="waiting_dependency"}` for the skipped target.
A dependency cycle among targets declared in the same repository rejects that
repository's batch before image writeback or apply. The error lists unresolved
target refs. Other watched repositories still reconcile.

## RolloutSet list generator

To avoid N copies of the same config, commit one `kind: RolloutSet` with a
**list** or **cluster** generator. The watcher expands it in memory into ordinary
`RolloutConfig`s (Git holds the template; generated configs are not written
back). Each element must produce a unique `target.ref`. Matrix generators are
not in this build.

### List generator

```yaml
apiVersion: rollops.klarlabs.de/v1
kind: RolloutSet
metadata: { name: web }
generators:
  - list:
      elements:
        - { name: east, kubeconfig: /etc/rollops/east, context: east }
        - { name: west, kubeconfig: /etc/rollops/west, context: west }
template:
  spec:
    target:
      kind: kubernetes
      ref: "web@{{name}}"
      criticality: low
      spec:
        kubeconfig: "{{kubeconfig}}"
        context: "{{context}}"
        namespace: web
        resource: deployment/web
        manifestFrom: { path: deploy/web.yaml }
    strategy: { type: rolling }
```

### Cluster generator

Point `ROLLOPS_CLUSTERS` at a registry file the daemon loads at boot:

```yaml
# /etc/rollops/clusters.yaml
clusters:
  - { name: east, kubeconfig: /etc/rollops/clusters/east, context: east, labels: { tier: prod, env: prod } }
  - { name: west, kubeconfig: /etc/rollops/clusters/west, context: west, labels: { tier: prod, env: staging } }
  - { name: dev,  kubeconfig: /etc/rollops/clusters/dev,  context: dev,  labels: { tier: dev } }
```

```yaml
kind: RolloutSet
metadata: { name: web }
generators:
  - cluster:
      selector: { matchLabels: { tier: prod } }   # empty selector → all clusters
template:
  spec:
    target:
      kind: kubernetes
      ref: "web@{{cluster.name}}"
      env: "{{cluster.labels.env}}"
      criticality: low
      spec:
        kubeconfig: "{{cluster.kubeconfig}}"
        context: "{{cluster.context}}"
        namespace: web
        resource: deployment/web
        manifestFrom: { path: deploy/web.yaml }
    strategy: { type: rolling }
```

Placeholders: `name`, `kubeconfig`, `context`, `cluster.name`,
`cluster.kubeconfig`, `cluster.context`, and `cluster.labels.<key>`.

## Plan and doctor

`rollops rollout plan path/to/set.yaml` and `rollops doctor path/to/set.yaml` expand the
set the same way the watcher does and preview **all** generated targets
(MCP/HTTP/gRPC `plan` too). `rollops rollout apply` of a `RolloutSet` is refused —
reconcile applies each generated config. For cluster generators, set
`ROLLOPS_CLUSTERS` in the one-shot environment as well as on the daemon.
`doctor` reports the registry size when that env is set.

## Fleet status

After a RolloutSet expands to `web@east`, `web@west`, …, ask the daemon for an
aggregate of the **latest** phase per matching target:

```bash
rollops fleet web          # or: web@
# web: 9/10 promoted (1 active)
#   web@awaiting	awaiting-approval	ro-…
#   web@east	promoted	ro-…
```

The same report is available over HTTP (`GET /v1/target-groups?filter=web`),
gRPC (`RollOps.GetFleetStatus`), and MCP (`get_fleet_status`). The totals
include targets with visible rollout activity. Environment-scoped readers can
see v1 deployments authorized by the recorded environment binding. Retained
rollout IDs require target or global status access. Use `--page-size` and
`--page-token` to navigate the members and `--output json` for machine output.

Matrix/`git` generators and multi-daemon Studio fleet dashboards remain out of
scope. This is one daemon’s prefix rollup, not a control plane.

## Fleet view (Studio)

Per-target multi-cluster is deliberately leaner than a cluster-registry control
plane. Aggregating **many daemons** into one fleet dashboard (with RBAC, audit,
and cross-tenant views) is the job of the commercial Studio layer; the OSS
daemon stays a single, self-contained control loop over the clusters its targets
name.
