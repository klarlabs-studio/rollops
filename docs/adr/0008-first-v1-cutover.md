# ADR-0008 — First v1 cutover

- Status: accepted
- Date: 2026-12-05

## Context

Rollops has published v0 releases. The first stable release is the boundary
for consolidating the application on the typed release and deployment model.
The target and catalog contracts use v1.

## Decision

The first stable release uses one typed workflow for deployment targets,
configuration, CLI, HTTP, gRPC, MCP, UI, and daemon reconciliation. Every
built-in target implements Target v1. Target plugins declare and serve
`target/1`. This supersedes the period of dual target plugin support in
ADR-0006 at the first stable boundary. The plugin manifest handshake, safety
policy, and capability ceiling continue to apply.

Each entry point moves to the same application services as its typed
equivalent becomes available. Preserve existing rollout behavior by moving it
into those services. Before retiring a v0 entry point, verify the corresponding
v1 operations, migration of relevant configuration and state, and preserved
history. Existing RolloutConfig files have a supported translation path under
INV-016.

## Cutover order

1. Bind every built-in target and target plugin to Target v1.
2. Extend the typed deployment service beyond one inline Kubernetes image.
   Cover file artifacts with digest verification, Kubernetes manifests and
   Helm, progressive strategies, and the verification and rollback behavior
   used by existing configurations.
3. Make the migration preview actionable. Translate complete configurations
   into catalog resources, report unsupported options explicitly, and verify
   the resulting plans against the original workflows. Preserve operational
   history and any state needed for rollback.
4. Move CLI, HTTP, gRPC, MCP, UI, and the daemon's GitOps, drift, and reconcile
   paths to the shared services. Exercise the same policy decisions and
   deployment outcomes across entry points.
5. Verify representative project rollouts and upgrades from a v0 database.
   Retire the v0 execution paths once their replacements pass these checks.

The checked-in examples exercise gaps in the current preview: Helm,
manifest sources, SSH payloads, canary steps, analysis, flags, and scheduled
rollouts. Use them as parity cases alongside project-specific configuration.

## Affected invariants

INV-004, INV-005, and INV-006 govern the shared application services.
INV-008 preserves the local in-process path. INV-012, INV-014, and INV-015
govern target errors, capabilities, and replay. INV-016 governs configuration
translation.
