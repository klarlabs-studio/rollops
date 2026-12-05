# Rollops v2 daemon API

The daemon serves HTTP/JSON under `/v2` and gRPC as `rollops.v2.RollOps`. Both
use daemon authentication and the same RBAC and deployment policy. The daemon
also serves the existing v1 APIs. The [protobuf schema](../proto/rollops/v2/rollops.proto)
defines requests, responses, and enums for both v2 transports. HTTP uses
protobuf JSON with snake_case field names.

Catalog creation requires `catalog.manage`, which the default administrator
role grants. Add this permission to the equivalent role when using a custom
policy. Catalog reads require unscoped `rollouts.status`. Deployment permissions
can be scoped to the target or environment. The server identifies the caller
from the bearer token. Requests do not include an actor.

## Deploy a release

1. Create a project and environment under `/v2/projects`. Register the artifact
   with its digest, then create the release with its source revision and artifact
   references. The current deployment adapter supports a single Kubernetes
   workload with a rolling strategy and a pinned OCI image.
2. Send `POST /v2/environments/{id}/deployments:plan` with `release_id` and
   `strategy: STRATEGY_ROLLING`. Planning reads the target and records the
   proposal and policy decision.
3. When policy requires approval, a permitted reviewer sends
   `POST /v2/deployment-plans/{id}:review` with the exact `plan_hash` and a
   `granted` boolean. Denials also require a `reason`.
4. Send `POST /v2/deployment-plans/{id}:apply` with `plan_hash`. HTTP returns
   202 once the deployment is recorded. An admitted deployment continues
   after the request disconnects. The daemon marks interrupted applies as
   failed after the target lease clears. Inspect the target after a failure
   before planning again.
5. Poll `GET /v2/deployments/{id}` and inspect
   `GET /v2/deployments/{id}/events`. Apply completion moves the deployment to
   verification. Use `:verify` to run the checks and obtain a verification
   run ID. Use `:promote` to run the promotion gates and finish the deployment.
6. Use `:rollback` to restore the previous distinct, promoted deployment for
   the same environment when the existing rollback safety checks allow it.
   Use `:cancel` to stop further work on an eligible deployment. Cancellation
   leaves changes that already reached the target in place.

## Retries and errors

Pass `Idempotency-Key` in HTTP or `idempotency_key` in the gRPC request. The
same caller can retry an operation over either transport. An identical request
reuses the recorded resource. A key with different inputs, or an unfinished
receipt whose outcome is uncertain, returns `CONFLICT`. Read the resource or
timeline to inspect an uncertain outcome. Artifact registration uses its
digest for replay.

HTTP errors include `code` and `message`. The equivalent gRPC status includes
the same code in `google.rpc.ErrorInfo.reason`. An expired plan, changed
target state, or hash mismatch returns `PLAN_STALE`. Create and review a new
plan in that case. An unmet review requirement returns `APPROVAL_REQUIRED`.

List endpoints accept `page_size` and an opaque `page_token`. Use the
response's `next_page_token` to continue. Environment reads return target
configuration and variable keys only. Keep command reasons free of credentials
and other secrets because reasons appear in the deployment timeline.

## MCP

Set `ROLLOPS_MCP_ADDR` to enable the daemon's MCP listener. MCP callers send
a bearer token configured in `ROLLOPS_MCP_TOKENS_FILE`, a JSON object mapping
tokens to agent names. `ROLLOPS_MCP_TOKENS` accepts the same JSON when no file
is configured. Each token authenticates as `agent:<name>`. The listener
requires TLS on external addresses and requires a client certificate when a
client CA is configured.

The typed tools share the HTTP and gRPC rollout service and policy. Default
agents can inspect and plan. Grant `catalog.manage` to agents allowed to
create releases. Grant `rollouts.apply`, `rollouts.promote`, or
`rollouts.rollback` to agents allowed to perform those actions, scoped to
the appropriate targets. Verify uses `rollouts.promote` and cancel uses
`rollouts.apply`. A permitted reviewer records plan approvals via HTTP or
gRPC.

| Workflow | Tools |
| --- | --- |
| Catalog | `rollops.inspect_environment`, `rollops.list_releases`, `rollops.create_release` |
| Plan and apply | `rollops.plan_deployment`, `rollops.explain_plan`, `rollops.apply_plan` |
| Inspect | `rollops.get_deployment`, `rollops.get_timeline` |
| Verify and advance | `rollops.verify_deployment`, `rollops.promote_deployment`, `rollops.rollback_deployment`, `rollops.cancel_deployment` |

Tool results include a structured `data` object using the v2 field names.
Plan results include `approval_required`, which describes the stored policy
requirement. Pass the exact `plan_id` and `plan_hash` to apply, then poll
using the returned deployment ID. Tool failures expose `error.code` and
`error.message`. Approval and stale-plan failures also include
`next_actions`. List tools use the same pagination fields as HTTP and gRPC.
Pass `idempotency_key` to retry a mutation with the same authenticated
principal. Legacy tools remain available under `rollouts.*`.
