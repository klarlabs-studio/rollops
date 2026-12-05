# Verify — dry-running the post-deploy gate

`verify` answers one question: **would this rollout promote right now?**

It runs the same post-deploy gate the automatic path and `promote` run — target
health, the smoke test, and (when enabled) metric analysis — reports each gate,
and changes nothing. No phase transition, no promotion, no rollback, no history
entry.

```sh
rollops rollout verify ro-7f31c2
```

```
rollout ro-7f31c2: verifying
health		pass	healthy
smoke		pass
analysis	skipped	no metric analysis configured
verify: ok (nothing changed)
```

A failing gate prints the whole list and exits non-zero, so it composes:

```sh
rollops rollout verify ro-7f31c2 && rollops rollout promote ro-7f31c2
```

```
rollout ro-7f31c2: verifying
health		pass	healthy
smoke		fail	smoke test exit 1 (expected 0)
analysis	not-run
Error: verify: smoke test exit 1 (expected 0)
```

## "Dry run" means nothing is *changed*, not that nothing is *run*

The gates really execute. A configured smoke test runs its command on the daemon
host (under the same confinement policy as the automatic path), and metric
analysis queries the metrics backend. What a dry run guarantees is that no
rollout state is written.

This is why `verify` is authorized as **promote** permission, not a read
permission — a view-only caller must not be able to trigger command execution on
the daemon host.

## Gate statuses

| Status         | Meaning                                      |
| -------------- | -------------------------------------------- |
| `pass`         | The check produced sufficient evidence.      |
| `fail`         | The observed result breached the check.      |
| `inconclusive` | Evidence is missing, for example unknown health or an empty metric response. |
| `error`        | The check could not run or evaluate its result. |
| `cancelled`    | Verification was interrupted.                |
| `skipped`      | The check is unconfigured or disabled.       |
| `not-run`      | An earlier check stopped the run.            |

Checks run in order **health → smoke → analysis**. The first blocking result
stops verification and determines the reason in the report. Promotion requires
at least one passing check and no blocking result. Completing apply leaves
verification pending.

## Where the gate config comes from

The rollout stores its smoke and analysis descriptors at deploy time. Verify
and promote use those descriptors. The automatic path also honors captured
checks across config updates and uses the supplied config to fill missing
descriptors on older and scheduled rollouts. Target health always runs.

## Blocking results

An unreadable descriptor returns an error. When a check reports a blocking
result, the report returns `ok: false` and a reason. The HTTP response is 200.
The automatic path keeps inconclusive, errored, or cancelled verification in
`verifying` for another attempt. An observed failure can trigger the configured
auto-rollback.

## Surfaces

| Surface  | Call                                        |
| -------- | ------------------------------------------- |
| CLI      | `rollops rollout verify <rollout-id>`               |
| HTTP API | `POST /v1/verify` `{"id": "<rollout-id>"}`  |
| gRPC     | `RolloutService.Verify`                     |
| MCP      | `rollouts.verify`                           |

All four run the identical engine code path.

## Relationship to `promote`

**`verify` is `promote`'s dry run.** They enforce the same gates, in the same
order, from the same captured descriptors — one code path, two entry points. If
`verify` passes, `promote` passes; if `verify` fails, `promote` refuses.

```sh
rollops rollout promote ro-7f31c2
```

```
Error: engine: promote: health check failed: target is unhealthy; force the promote to override
```

The rollout stays in `verifying`. Nothing partial happened.

### Forcing past a gate

When the gate itself is wrong — a flaky probe, a metrics backend that is down,
a smoke test broken by something unrelated — override it:

```sh
rollops rollout promote ro-7f31c2 --force
```

The bypass is **never silent**. It is recorded twice:

- on the rollout's note: `promote: post-deploy gates bypassed (forced)`
- in the audit trail: `promote … promoted (post-deploy gates bypassed: forced)`,
  attributed to the identity that forced it

| Surface  | Override                                       |
| -------- | ---------------------------------------------- |
| CLI      | `rollops rollout promote <id> --force` (or `-f`)       |
| HTTP API | `POST /v1/promote` `{"id": "...", "force": true}` |
| gRPC     | `RolloutService.Promote` with `force: true`    |
| MCP      | `rollouts.promote` with `force: true`          |

This mirrors `rollback --force`, which overrides the migration
backward-compatibility gate the same way.

**The web console never forces.** It always promotes with the gates enforced.
Overriding is deliberate break-glass work, and it stays somewhere you have to
type a flag rather than click a button.
