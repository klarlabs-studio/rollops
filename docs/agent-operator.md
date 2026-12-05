# Agent operator runbook

This is the **operator contract** (tokens, policy, TLS, tool list). For the
narrative proof strangers should follow, see
[agent-walkthrough](agent-walkthrough.md).

This page lets a **named agent** (Claude, Cursor, or any MCP client) drive
rollouts through the embedded MCP surface — the same loop you already dogfood.
Cluster/VPS wiring is operator work: set the env on the running `rollopsd` and
reload.

Default `agent:*` can **plan and status only**. Deploy is an opt-in grant.

## 1. Serve MCP

MCP is off until an address is set. Loopback for a same-host agent:

```
ROLLOPS_MCP_ADDR=127.0.0.1:8091
```

Non-loopback binds require TLS (`ROLLOPS_TLS_CERT` / `ROLLOPS_TLS_KEY`). With
`ROLLOPS_TLS_CLIENT_CA` set, MCP requires a client certificate as well as a
bearer token. See [TLS](tls.md).

Startup log when it is on:

```
rollopsd: MCP serving on 127.0.0.1:8091 (per-caller bearer auth, N token(s), TLS=… mTLS=…)
```

## 2. Tokens file

Each MCP caller presents `Authorization: Bearer <token>`. The token maps to an
agent **name**, not a role. Prefer a file (not an env var):

```
ROLLOPS_MCP_TOKENS_FILE=/etc/rollops/mcp-tokens.json
```

```json
{"<token-a>": "claude"}
```

No tokens configured → every call is `403`. Rotation is `SIGHUP`. Details:
[MCP tokens](mcp-tokens.md). Snippet: [examples/agent-loop/mcp-tokens.example.json](../examples/agent-loop/mcp-tokens.example.json).

## 3. Grant deploy (opt-in)

Bootstrap `agent:*` stays plan+status. Bind **one** named agent to the built-in
`agent-deploy` role — plan, apply, rollback, status, promote/verify. Not freeze,
not approve.

```
ROLLOPS_POLICY_FILE=/etc/rollops/rbac-agent-deploy.yaml
```

```yaml
bindings:
  - subject: agent:claude
    roles: [agent-deploy]
```

Shipped snippet: [rbac-agent-deploy.yaml](rbac-agent-deploy.yaml) (edit the
subject to match your token name). Do **not** bind `agent:*` to `agent-deploy`.
`SIGHUP` reloads the policy. See [RBAC](security-rbac.md).

## 4. Point Claude or Cursor at MCP

HTTP MCP endpoint: `POST http://127.0.0.1:8091/mcp` (or `https://…` with TLS)
with `Authorization: Bearer <token>`. The embedded MCP server speaks Streamable
HTTP (`go.klarlabs.de/mcp`): clients must send `Mcp-Method` (JSON-RPC method) and
`MCP-Protocol-Version` on each POST. Cursor / Claude Desktop SDKs do this;
raw `curl` must set the headers explicitly.

**Cursor** — project or user MCP config (example under
`examples/agent-loop/cursor-mcp.example.json`):

```json
{
  "mcpServers": {
    "rollops": {
      "url": "http://127.0.0.1:8091/mcp",
      "headers": {
        "Authorization": "Bearer <token-a>"
      }
    }
  }
}
```

**Claude Desktop** — same URL + bearer header in its MCP server entry (shape
varies by Desktop version; use the HTTP/SSE transport your build documents).
The contract is identical: one named token → one agent identity → RBAC.

Never paste a live token into a chat transcript. Create the tokens file in your
own terminal.

## 5. Tool flow (the loop)

1. Use `rollops.list_environments` and `rollops.list_releases` to select an
   environment and a registered release. Call `rollops.plan_deployment` to
   record the proposal and its policy decision.
2. Read the stored proposal with `rollops.explain_plan`. When
   `data.approval_required` is true, give the reviewer the plan ID and hash.
   An authorized reviewer can record the decision through `rollops.review_plan`,
   the v1 API, or the dashboard.
3. Use `rollops.apply_plan` with the stored plan ID and hash. Poll
   `rollops.get_deployment` with the returned deployment ID. For actions that
   change state, reuse the same `idempotency_key` when retrying the same request.
4. Use `rollops.get_timeline` for deployment or plan events and
   `rollops.get_fleet_status` for a rollout group. `rollops.list_target_history`
   accepts a target ref or an original rollout ID.
5. Run checks with `rollops.verify_deployment`, then call
   `rollops.promote_deployment` if policy allows. Use `rollops.pause_deployment`
   and `rollops.resume_deployment` for a canary, or `rollops.rollback_deployment`
   to restore the previous promoted deployment when rollback checks allow it.

See the [v1 MCP tool and permission reference](api-v1.md#mcp) and the
[agent walkthrough](agent-walkthrough.md).

## 6. Agent-grade provenance (opt-in)

When `ROLLOPS_COSIGN_KEY` is set, shared boot enables cosign **enforce** before
deploy (CLI and daemon). Without it, agents can still deploy — artifacts are
**not** provenance-checked. For an agent-grade bar, set the key on `rollopsd`
and pin signed images. See boot / security docs; example comment in
[examples/agent-loop/rollopsd.env.example](../examples/agent-loop/rollopsd.env.example).

## 7. Mixed infrastructure

Use the same agent loop for releases targeting Kubernetes, SSH, or FTP.
The [v1 migration guide](api-v1.md#preview-a-legacy-config-migration) covers
binding existing targets to catalog environments.

## Cluster

On the in-cluster Deployment this is env vars plus mounted files (tokens JSON,
policy YAML, optional cosign public key). Enabling it in the live fleet is an
operator change, not a Rollops release step.
