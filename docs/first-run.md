# Deploy your first v1 release

From a Rollops checkout, you need Go, `jq`, `shasum`, and `kubectl` connected
to a disposable Kubernetes cluster. These commands create one namespace,
deploy a digest-pinned pause container, and keep the Rollops state in a
temporary SQLite database. Run the blocks in the same shell.

## Create an environment

```sh
make build
rollops="$PWD/bin/rollops"
demo_dir=$(mktemp -d)
export ROLLOPS_DB="$demo_dir/rollops.sqlite"
unset ROLLOPS_DAEMON
namespace="rollops-demo-$(date +%s)"

kubectl config current-context
kubectl create namespace "$namespace"

project_id=$("$rollops" project create quickstart --output json | jq -er .id)
jq -n --arg project "$project_id" --arg ns "$namespace" '{
  projectId: $project,
  name: "dev",
  kind: "ENVIRONMENT_KIND_DEVELOPMENT",
  targets: [{
    name: "pause",
    driver: "kubernetes",
    config: {
      ref: {literal: ("quickstart/dev/" + $ns)},
      namespace: {literal: $ns},
      resource: {literal: "deployment/pause"}
    }
  }]
}' > "$demo_dir/environment.json"
env_id=$("$rollops" environment create "$demo_dir/environment.json" --output json | jq -er .id)
```

## Register the manifest and release

Stage the exact YAML bytes under the project ID. The release identifies those
bytes by digest and records the checkout used to generate the example.

```sh
export ROLLOPS_ARTIFACT_ROOT="$demo_dir/artifacts"
mkdir -p "$ROLLOPS_ARTIFACT_ROOT/$project_id"
manifest="$ROLLOPS_ARTIFACT_ROOT/$project_id/pause.yaml"
cat > "$manifest" <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: pause
spec:
  replicas: 1
  selector:
    matchLabels: {app: pause}
  template:
    metadata:
      labels: {app: pause}
    spec:
      containers:
        - name: pause
          image: registry.k8s.io/pause@sha256:7031c1b283388d2c2e09b57badb803c05ebed362dc88d84b480cc47f72a21097
YAML

digest="sha256:$(shasum -a 256 "$manifest" | cut -d ' ' -f 1)"
size=$(wc -c < "$manifest" | tr -d '[:space:]')
jq -n --arg project "$project_id" --arg digest "$digest" --arg size "$size" '{
  projectId: $project,
  kind: "ARTIFACT_KIND_MANIFEST_BUNDLE",
  digest: $digest,
  size: $size,
  locator: "file:pause.yaml"
}' > "$demo_dir/artifact.json"
artifact_id=$("$rollops" artifact register "$demo_dir/artifact.json" --output json | jq -er .id)

jq -n --arg project "$project_id" --arg artifact "$artifact_id" --arg revision "$(git rev-parse HEAD)" '{
  projectId: $project,
  version: "1.0.0",
  source: {provider: "git", repository: "https://github.com/klarlabs-studio/rollops", revision: $revision},
  artifacts: [{role: "app", artifactId: $artifact}]
}' > "$demo_dir/release.json"
release_id=$("$rollops" release create "$demo_dir/release.json" --output json | jq -er .id)
```

## Plan, deploy, and promote

```sh
"$rollops" plan "$env_id" --release "$release_id" --strategy rolling --output json > "$demo_dir/plan.json"
plan_id=$(jq -er .id "$demo_dir/plan.json")
plan_hash=$(jq -er .hash "$demo_dir/plan.json")
"$rollops" plan show "$plan_id"
```

Review the plan before applying its exact ID and hash. If your policy requires
approval, submit it through a [separate reviewer](api-v1.md#release-cli).

```sh
deployment_id=$("$rollops" deploy "$env_id" --plan-id "$plan_id" --plan-hash "$plan_hash" --output json | jq -er .id)
kubectl -n "$namespace" rollout status deployment/pause --timeout=90s
"$rollops" verify "$deployment_id"
"$rollops" promote "$deployment_id"
"$rollops" timeline "$deployment_id"
```

To remove the sample Kubernetes resources, use
`kubectl delete namespace "$namespace"`.

For daemon access, scoped identities, and GitOps desired releases, see the
[v1 guide](api-v1.md).
