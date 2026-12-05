# Optional Integrations

Optional integrations are provider seams. Rollops defines the contract and
validation, but core does not require SaaS vendors or external control planes.

## Feature Flags

A v1 deployment can update a feature flag during a canary or at promotion.
Bind a reviewed feature flag provider to the target. The provider checks the
reviewed revision when it updates the flag and supports safe retry after a
restart. See the [provider guide](feature-flags.md) for the contract and
marketplace compatibility.

## Governance

`internal/governance.Hook` accepts an injected provider and validates a
governance request before calling it:

- action is required
- target ref is required
- nil provider is inert and allows the action
- denial always carries a reason
- evidence is returned as structured key/value data

The hook can approve, reject, or annotate rollout actions without replacing the
hard Rollops policy floor, RBAC checks, or audit attribution.

This is now a shipped feature rather than only a seam. `Apply` calls the hook after
the risk gate, a generic HTTP provider is configured from `ROLLOPS_GOVERNANCE_URL`,
and a refusal blocks the deploy rather than escalating it to approval. Unset means no
gate; once set, an unreachable governor also denies. See
`docs/external-governance.md` for the wire contract and the reasoning.
