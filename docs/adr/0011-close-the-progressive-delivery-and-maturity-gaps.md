# ADR-0011 — Close the progressive-delivery and maturity gaps, after ADR-0010

- **Status:** partly accepted. Accepted by the owner on 2026-12-26: item 1.4
  (analyse at every canary step) and item 2 (declared analysis fails closed;
  an inconclusive pause counts as failed after a time limit, default 10
  minutes, with no way to switch it off). Implemented in #399, #400 and #413:
  the limit is `canaryInconclusiveTimeout` on the target binding (1 minute
  to 24 hours, unset means 10 minutes), recorded in the reviewed plan, and it
  applies to all of that target's canary checks. Also accepted on
  2026-12-26: an unclear hold is measured again before its limit (item 2,
  "Measure the hold again"), target-health holds included. Items 1.1 to 1.3 (router
  port, Traefik adapter, router choice) were **not chosen** by the owner on
  2026-12-27 (see section 1); items 3 and 4 remain proposed.
- **Date:** 2026-12-08
- **Spec:** `docs/architecture/rollops-next.md` §9.5, Phase D, Phase F, §42.4, R6, R9 · ADR-0006, ADR-0010
- **Invariants touched:** INV-001, INV-003, INV-010, INV-011, INV-014, INV-015
- **Decides:** the order, scope and acceptance criteria of four follow-ups:
  the three gaps that ADR-0010 names under "Where RollOps trails", and the
  interoperability proofs of ADR-0010's vendor-neutral amendment

## Ordering constraint

This work starts only after the ADR-0010 change has landed and nox-intelligence
v0.31.0 has been released through it. Each item below is its own pull request,
under the same rules: test-first, no live cluster or registry in unit tests,
and disk and load checks before each build and push.

## Context (read from the code and cluster on 2026-12-08)

- **Weighted traffic already exists, for Gateway API only.**
  `internal/trafficrouting` patches the `backendRefs` weights of a reviewed
  `HTTPRoute` (`gateway.go`, `reviewed_gateway.go`). The engine sets them per
  canary step (`internal/engine/stepper.go`, `recordStep`), and rollback
  restores the reviewed weights (`docs/traffic-routing.md`). The port is
  Gateway-shaped (`ReviewedGateway`, `GatewayWeights`, `GatewayExposure`), and
  `internal/config/validate.go` rejects any provider other than `gateway`.
- **Production cannot use it.** Traefik 3.7.13 runs with the
  `kubernetescrd` and `kubernetesingress` providers. The Gateway API CRDs are
  installed, but there is no `GatewayClass`, and Traefik's
  `kubernetesgateway` provider is off. `noxintel` is exposed through a plain
  `Ingress`. The `TraefikService` CRD is present, and no `TraefikService`
  exists yet.
- **Without a router, a Kubernetes canary is a health-gated bake.** The
  Kubernetes target declares no `traffic-splitting` capability
  (`internal/target/kubernetes/kubernetes.go`). `HonestStrategy()` reports
  "health-gated bake, not a traffic split". This honesty stays.
- **Analysis runs once, at full weight.** `PlanFor` always ends a canary at
  100% (`ensureFull`, `internal/progressive/progressive.go`), and the engine
  runs canary checks only at the last step (`stepper.go`,
  `idx == len(plan.Steps)-1`). With a router, the canary therefore takes all
  traffic before any metric is read.
- **Missing metrics already block, but by pausing.**
  - A v1 Prometheus check with no `ROLLOPS_PROMETHEUS_URL` cannot be planned
    (`internal/app/deploy/prometheus.go`, `ErrUnsupportedPlan`).
  - An unreachable provider, an error status, no data or a non-finite value
    makes a sample inconclusive (`internal/analysis/analysis.go`).
  - An inconclusive canary pauses, and verification blocks promotion
    (`docs/api-v1.md`, "Prometheus verification").
  - The pause has no bound, and it holds whatever weight the canary has
    reached.
- **The conformance suite exists but only runs in-process.**
  `pkg/conformance/v1` has ten axes and runs against the Kubernetes, SSH and
  FTP targets. Its package comment promises `rollops target verify` for
  plugins, and that command does not exist. Nothing feeds a `v1grpc.Client`
  plugin connection into the suite.
- **Examples.** There are no end-to-end examples on a disposable cluster.
  `test/integration` uses docker-compose for SSH, FTP and Prometheus. There is
  no interop guide for Flux or Argo CD.

## Decision

### 1. Real progressive delivery: one router port, two adapters

> **Items 1.1 to 1.3 not chosen (owner, 2026-12-27, #401).** Weighted
> traffic through Traefik goes through Traefik's own Gateway API provider and
> a `GatewayClass`, with the reviewed Gateway API router RollOps already has.
> That needs no router port and no Traefik adapter in RollOps, so there is no
> second router to build and maintain. The path below was the alternative;
> it stays here as the record of what was weighed. Item 1.4 (analyse at every
> step) is accepted and built. Enabling the provider in a cluster is
> operations work outside RollOps: documented, and tried in a throwaway
> cluster.

1. **Generalize the port.** Rename the Gateway-specific port into
   `trafficrouting.ReviewedRouter`. Exposure becomes a list of
   `{stable, canary}` weight pairs, plus a revision and a receipt. It keeps
   the existing semantics:
   - inspect at plan time, and record identity, generation and original
     weights;
   - recheck before apply;
   - set the weights with the revision check and the idempotent receipt;
   - restore the reviewed baseline on rollback.

   The Gateway API adapter is the current code, moved behind the port with no
   change in behaviour. Its existing tests must pass unchanged.
2. **Add a Traefik adapter** over a `traefik.io/v1alpha1` `TraefikService`
   with a `weighted.services` list of exactly two Kubernetes Services. The
   binding is typed, next to `gatewayTraffic`:
   `traefikTraffic: {traefikService, stableService, canaryService}`. These
   rules mirror the Gateway rules:
   - same namespace and context as the workload;
   - exactly two weighted entries, which must be the bound Services;
   - no mirroring and no nested `TraefikService`;
   - the canary weight is zero before each new deployment.

   The `IngressRoute` points at the `TraefikService`. RollOps reviews that
   reference but does not own the route.
3. **Choose the router by declared capability, not by name.** A binding with
   a router makes the plan record "canary: weighted N% through
   `<kind>/<name>`". A binding without one keeps "health-gated bake, not a
   traffic split" (INV-014).
4. **Analyse at every step, before increasing the weight.** Each canary step
   is: set weight w, bake, then run the admitted checks. Only a pass advances
   to the next weight.
   - **A failure** sets the canary weight to 0 by restoring the reviewed
     baseline. If `automaticRollback` is set, it then rolls the workload
     back. This is Phase F's acceptance criterion and §42.4.
   - **An inconclusive result** holds the current weight. It never advances
     (see item 2).

**Acceptance criteria**
- A table test runs the Traefik adapter against a fake `kubectl` runner and
  covers:
  - weights set per step;
  - a revision conflict blocks;
  - a replayed receipt is a no-op;
  - a third backend, a mirror or a nested service is rejected at plan time;
  - rollback restores the exact reviewed weights.
- The Gateway adapter tests pass unchanged behind the new port.
- An engine test with a fake router and fake metrics covers:
  - steps 10, 50 and 100 with a failure at 50: the weights end at 0/100, the
    workload is rolled back, and the analysis never ran at 100;
  - all steps passing: the weights reach 100 only after the analysis passed
    at 50.
- A plan without a router still reports "not a traffic split". A plan with
  one reports the router identity and never claims a split it did not
  observe.
- Planning makes no change to the `TraefikService` (INV-001). A test asserts
  no mutating `kubectl` call happens during plan.
- `docs/traffic-routing.md` documents both routers. It names the cheaper
  production path: enabling Traefik's `kubernetesgateway` provider plus a
  `GatewayClass` would let the existing Gateway adapter work without new code.
  That is a cluster change. The owner keeps it as a documented option and will decide it later (2026-12-08).

### 2. Safe defaults: declared analysis fails closed

When a binding declares analysis, a missing or unusable measurement must never
advance, promote or report success.

- **Keep, and pin with tests:** an unset endpoint refuses the plan. Unreachable,
  5xx, error status, empty vector, multi-series without a reduction, NaN and
  timeout are all inconclusive.
- **Add a bound to an inconclusive pause.** `inconclusiveTimeout` sits on the
  check, defaults to 10 minutes and is capped by the existing sampling bounds.
  When it expires, the result is treated as a failure and the item 1 failure
  path runs (weight 0, rollback if automatic). Before that, the pause holds
  its weight and is visible in status with the reason. A bounded fail-closed
  is safer than leaving a canary indefinitely at partial weight.
- **Measure the hold again** (accepted 2026-12-26). While a canary holds its
  weight on an inconclusive reading, and before its time limit, the daemon
  runs the step's checks again under the target lease at the step's interval
  (its bake time, at least one minute, at most half the limit). A pass
  resumes the same step with a fresh bake and never raises the weight; a
  failure takes the failure path at once; an inconclusive reading keeps the
  hold. The limit counts from the first inconclusive reading of the step and
  is not reset by a pass that does not survive the fresh bake. A person's
  pause is never re-measured and never expires. Holds on target health are
  measured the same way.
- **No opt-out.** There is no fail-open setting. An operator who wants
  readiness-only gates removes the analysis from the binding. That is a
  reviewed change, like any other.

**Acceptance criteria**
- A table test runs the v1 check against a fake provider. Each failure mode
  above yields inconclusive, never pass, and the canary never advances.
- A timer-driven test shows that an inconclusive pause past
  `inconclusiveTimeout` takes the failure path exactly once. Resuming before
  the timeout restarts the bake.
- `docs/metric-analysis.md` gains a worked example from
  Nox-HQ/nox-intelligence#194. Since v0.31.0, a lookup that hits the 22 s
  batch budget is answered as `incomplete` on purpose. So
  `incompleteAnswers == 0` would fail healthy cold-cache releases. The example
  shows how to express that as a bounded rate. A separate budget-cut signal,
  `nox_intel_hydration_unhydrated_total`, keeps page-cap cuts strict. The
  example also respects the eight-query limit of a v1 check.

### 3. Maturity: conformance for plugins, end-to-end examples, interop

1. **`rollops target verify <plugin>`.** It runs `pkg/conformance/v1`
   against an out-of-process `target/1` plugin through the existing pinned
   handshake and `v1grpc.Client`. It prints one machine-readable line per
   axis: pass, fail or not-applicable. It exits non-zero on any failure.
2. **End-to-end examples on kind**, under `examples/e2e/`, each with a script
   that creates and deletes its own cluster:
   - (a) the ADR-0010 path: a signed image, an inline declaration, a merge,
     admission, deploy;
   - (b) a canary through Traefik with a Prometheus check: one passing
     release, and one release whose failing metric rolls back.

   They run in an opt-in CI job, never in `go test ./...`.
3. **`docs/interop-flux-argo.md`** for teams on Flux or Argo CD. It covers:
   - which tool owns which object;
   - how to avoid two reconcilers fighting over one workload (RollOps owns
     the image field, or the other tool ignores it);
   - how an existing Flux `ImageUpdateAutomation` or Argo CD Image Updater
     setup maps to an ADR-0010 declaration.

**Acceptance criteria**
- A test builds a minimal in-repo plugin and runs `target verify` against it
  through the real handshake. A deliberately broken plugin (non-idempotent
  apply) fails on the right axis.
- Each e2e script passes on a fresh kind cluster in the opt-in job and leaves
  nothing behind.
- The interop doc names only behaviour that the cited official docs state,
  in the same way as ADR-0010.

### 4. A supply chain that works with any CI and signer

The owner direction of 2026-12-08 is that RollOps must not depend on warden or
kiln, and must work with any CI and signer, as Flux and Kargo do. The ADR-0010
implementation already admits on standard fields alone. Its tests show that a
second SLSA v1 builder is admitted only when configured, that keyless identity
and issuer reach cosign, and that builder extensions are ignored. These items
prove that against real producers and close the remaining gaps:

1. **Builder-agnostic admission, proven with two independent producers.**
   Use GitHub Actions with `slsa-github-generator`, plus kiln. Three gaps
   found while writing ADR-0010 belong here:
   - The provenance signer can differ from the image signer. A keyless
     pipeline often signs the image as its own workflow and the provenance as
     the generator's reusable workflow. This needs a separate provenance
     identity setting.
   - Identity matching by regular expression (`--certificate-identity-regexp`),
     so one policy covers every release tag.
   - Reading SLSA v0.2 provenance (`materials` and `builder.id`) alongside v1,
     since some producers still emit it.

   As an opt-in, verify Notation (Notary Project) signatures through a second
   signature verifier behind the same admission port.
2. **Source-commit trust from standard signatures.** Accept commits and tags
   signed with SSH, GPG or gitsign, checked against configured allowed
   signers. A source verification summary, such as a warden note, is an
   optional extra signal and is never required.
3. **Setup with no klarlabs tools.** Documentation and an example set RollOps
   up end to end with a generic CI, cosign and a public SLSA generator. The
   apply-time section of `docs/image-automation.md` gets neutral examples, with
   kiln and warden shown as one configuration among others.
4. **A per-image trust policy for the deploy-time gate.** That gate checks
   every image every watch deploys against one key and one builder list. On
   2026-12-08 the fleet ran third-party images that no configured builder
   signs: `postgres`, `redis`, `apache/age`, `timescale/timescaledb` and
   `chainguard/minio`. So the ADR-0010 bootstrap sets
   `ROLLOPS_ARTIFACT_GATE=off`. Replace that with policies keyed by registry
   or repository pattern, in the style of Sigstore policy-controller and
   Kyverno `verifyImages`. Each policy names its signer and, optionally, its
   builders. Images matched by no policy are refused, unless the operator
   explicitly lists them as unverified.
5. **No dependency on kiln or warden in the core.** A test lists the
   transitive imports of every package in the module (`go list -deps`) and of
   `go.mod`, and fails on any kiln or warden module path.

**Acceptance criteria**
- Admission accepts real fixtures captured from both producers, each only when
  its builder ID is configured. A tampered commit or repository in either is
  refused.
- Keyless admission with a separate provenance identity admits the
  `slsa-github-generator` fixture and refuses it when the identities are
  swapped.
- A Notation-signed fixture is admitted only with the Notation verifier
  configured. The default stays cosign.
- A commit signed with SSH, GPG or gitsign by an allowed signer passes. An
  unsigned or unknown-signer commit is refused when source trust is
  configured. A missing warden note never refuses on its own.
- The no-klarlabs walkthrough runs on the kind setup from item 3.
- With per-image policies, the 2026-12-08 fleet deploys with the gate
  enforcing. Each first-party image is checked against its builder, each
  signed third-party image against its own signer, and an image outside every
  policy is refused, unless it is listed as unverified, which is reported.
- The import test fails when a kiln or warden import is added, and passes on
  main.

## Consequences

- The routed canary becomes a real percentage split in production once a
  `TraefikService` fronts a workload. Moving `noxintel` to it is a reviewed
  manifest change in nox-intelligence, not part of this ADR.
- Per-step analysis costs one check per step instead of one per rollout, so a
  canary takes longer. That is the point.
- The port rename touches the Gateway code without changing behaviour. The
  unchanged tests are the evidence.

## Alternatives rejected

- **Adopt Argo Rollouts or Flagger for traffic.** RollOps would then not own
  the weights it must restore on rollback, and approvals would no longer bind
  to what actually shifts traffic.
- **Only enable Traefik's Gateway provider.** This is cheaper, and it is
  documented as an option. But it is a cluster change outside RollOps, and it
  would leave every Traefik-CRD estate without a split.
- **A fail-open option for flaky Prometheus.** This would trade a visible
  pause for a silent promotion, which is the failure mode INV-010 exists to
  prevent.
