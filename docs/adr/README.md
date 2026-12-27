# Architecture Decision Records

An ADR is required before introducing a new architectural primitive that
overlaps an existing one, and before relaxing any invariant in
[`../architecture/rollops-next.md`](../architecture/rollops-next.md) §40.

ADRs do **not** reopen the product principles (spec §1.4) without explicit
maintainer intent. Supersede an ADR rather than rewriting it.

## Format

`NNNN-short-kebab-title.md`, numbered sequentially from 0001. Each record
carries: status (`proposed` | `accepted` | `superseded by NNNN`), date, context,
decision, consequences, and the invariants or spec sections it touches.

## Pending decisions (spec §41)

These are named by the architecture spec and are not yet decided. Anyone
starting the relevant workstream writes the ADR first.

| #   | Decision                                                              | Blocks             | Record   |
| --- | --------------------------------------------------------------------- | ------------------ | -------- |
| 1   | UUIDv7 vs ULID for typed domain IDs                                    | R1, Phase A        | ADR-0001 |
| 2   | Event persistence in SQLite vs a dedicated Bolt continuation           | R5, Phase B        | ADR-0005 |
| 3   | Aggregate/projection transaction model                                 | R5, Phase B        | ADR-0003 |
| 4   | Typed target plugin RPC protocol (v1)                                        | R6, Phase D        | ADR-0006 |
| 5   | Config API version naming and domain (`rollops.dev/v1alpha1`)          | R14, Phase E       | —        |
| 6   | Remote executor transport                                              | Phase J            | —        |
| 7   | Artifact store abstraction boundaries                                  | R2, Phase A        | ADR-0004 |
| 8   | OpenTelemetry semantic conventions                                     | observability §28  | —        |
| 9   | PostgreSQL support threshold                                           | scale §3.3         | —        |
| 10  | Whether pipeline definitions live in the Project resource or separately | Phase H           | —        |

Numbering note: the records are numbered in the order they were written, not
by the §41 list. Decision #3 is ADR-0003 by coincidence; decision #7 is
ADR-0004, decision #2 is ADR-0005 and decision #4 is ADR-0006.

R5 and R6 are unblocked. Decision 5 is the next one needed, for R14.

## Decisions the spec did not anticipate

The spec also uses types it never defines. Those need a record too, and they are
listed here rather than above because §41 does not name them.

| Decision                                             | Blocks  | Record   |
| ---------------------------------------------------- | ------- | -------- |
| Shape of `TargetBinding`, `PolicyBinding`, lifecycle  | R2      | ADR-0002 |
| What a `DesiredState` holds for a release             | R7, R11 | ADR-0007 |
| First v1 cutover across rollout entry points          | R8, R14, Phase G | ADR-0008 |
| Reviewed workload retirement                        | R4, R14, Phase G | ADR-0009 (proposed; relinquishment amendment accepted 2026-12-27) |
| Git-declared releases admitted by verification      | Phase G (GitOps) | ADR-0010 |
| Traffic router port, fail-closed analysis, plugin conformance, vendor-neutral supply chain | Phase D, Phase F, R6, R9 | ADR-0011 (items 1.4 and 2 accepted; 1.1 to 1.3 not chosen; 3 and 4 proposed) |
| Git-declared workload for image releases; named-container image replacement | Phase G (GitOps) | ADR-0012 (proposed) |
| A watch's own admission key for its declared releases | Phase G (GitOps) | ADR-0013 (proposed) |
| Reviewed database hooks named by a declared release | Phase G (GitOps) | ADR-0014 (accepted 2026-12-27) |
