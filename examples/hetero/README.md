# SSH and Kubernetes migration fixtures

Preview how the same v1 workflow represents two existing target kinds.

```sh
bin/rollops migrate config examples/hetero/ssh.yaml
bin/rollops migrate config examples/hetero/kubernetes.yaml
```

The fixtures use example destinations. Supply the actual release inputs and
review any migration losses before registering the new catalog resources. See
the [v1 migration guide](../../docs/api-v1.md#preview-a-legacy-config-migration).
