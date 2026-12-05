# Verify a deployment

Apply completion moves a v1 deployment to verification. Run the reviewed checks
and inspect the result before promoting the deployment.

```sh
rollops verify "$deployment_id" --output json
rollops promote "$deployment_id"
```

Verification runs target health and any configured smoke and metric checks. It
records a verification run and leaves the deployment phase unchanged.
Promotion reruns the checks against current conditions and requires sufficient
passing evidence. A failed check blocks promotion. Review the report and the
deployment timeline before retrying.

| Surface | Verification operation |
| --- | --- |
| CLI | `rollops verify <deployment-id>` |
| HTTP | `POST /v1/deployments/{id}:verify` |
| gRPC | `rollops.v1.RollOps.VerifyDeployment` |
| MCP | `rollops.verify_deployment` |
| Dashboard | **Verify** on the deployment |

Verification requires `rollouts.promote` on the deployment scope because a
configured check can execute a command on the operator's host. See the
[v1 API guide](api-v1.md#deploy-a-release) for the full delivery sequence.
