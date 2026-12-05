# Deploy a release from an MCP client

This walkthrough uses the Rollops v1 catalog and a named MCP agent. Start
`rollopsd` with `ROLLOPS_MCP_ADDR` and configure a token for the agent. Grant
`rollouts.apply` and `rollouts.promote` on the intended target. A human with
review permission can approve plans that require it. See the [MCP operator
setup](agent-operator.md) and [v1 catalog and CLI guide](api-v1.md).

## 1. Find the environment and release

Call `rollops.list_projects`, `rollops.list_environments`, and
`rollops.list_releases` to select the environment and the immutable release.
For an existing RolloutConfig, use `rollops migrate config` to generate the
catalog inputs and check for unsupported options before registering them.

## 2. Plan and review

Call `rollops.plan_deployment` with `environment_id`, `release_id`, and a
strategy such as `STRATEGY_ROLLING`. Inspect `data.policy` for the risk,
reasons, and requirements. `rollops.explain_plan` can retrieve the saved plan
with its original hash.

If `data.approval_required` is true, give the reviewer the plan ID and hash. An
authorized reviewer can record the decision with `rollops.review_plan` using
`plan_id`, `plan_hash`, and `granted`. Denial requires a `reason`. Reviewers can
also use the CLI.

```sh
rollops review "$plan_id" --plan-hash "$plan_hash" --decision grant
```

## 3. Apply and verify

Call `rollops.apply_plan` with the exact `plan_id` and `plan_hash`. Use the
returned ID with `rollops.get_deployment` to follow the deployment. Call
`rollops.verify_deployment` with `deployment_id`, then call
`rollops.promote_deployment` when verification passes and policy allows it.
The same workflow applies to SSH, FTP, Kubernetes, and installed v1 targets.

## 4. Read the audit trail

Call `rollops.get_timeline` for the deployment. To see the retained
transitions for the target, call `rollops.list_target_history` with
`target_ref`. Each attributed transition includes an `actor` with its kind
and name. Use `rollout_id` to find the transitions from one original rollout.
