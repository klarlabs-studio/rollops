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

## Affected invariants

INV-004, INV-005, and INV-006 govern the shared application services.
INV-008 preserves the local in-process path. INV-012, INV-014, and INV-015
govern target errors, capabilities, and replay. INV-016 governs configuration
translation.
