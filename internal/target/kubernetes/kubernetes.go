// Package kubernetes is the first-party Kubernetes target — a "rich" target
// that queries live cluster state rather than a stamped file. It records the
// deployed checksum as an annotation on the managed resource and reads it back
// from the live cluster on Observe, so drift reflects the actual cluster, not a
// local marker.
//
// To honour the core constraint "no Kubernetes dependency", this target drives
// the cluster through the external kubectl binary via the Cluster interface —
// client-go is never compiled into the Rollops core. The logic is testable
// with an in-memory fake cluster.
package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// ChecksumAnnotation is where the deployed checksum is recorded on the resource.
const ChecksumAnnotation = "rollops.klarlabs.de/checksum"

// KeyAnnotation is where the idempotency key of the apply that last converged
// the resource is recorded. It lives on the cluster rather than in this process
// because the case §9.4 exists for is a crash between the call and its
// response: the retry comes from a process that has forgotten everything, so a
// memo held in memory is gone exactly when it is needed.
const KeyAnnotation = "rollops.klarlabs.de/idempotency-key"
const requestAnnotation = "rollops.klarlabs.de/apply-request"

type applyStamp struct {
	checksum      string
	key           string
	requestDigest string
}

// Cluster abstracts the live cluster operations the target needs.
type Cluster interface {
	// Apply applies the manifest and records checksum and key as annotations on
	// the resource. Both are written together: a key that outlived its checksum
	// would replay a result for a state that is no longer there.
	Apply(ctx context.Context, manifest []byte, stamp applyStamp) error
	// Preflight reports whether Apply would be accepted, changing nothing.
	Preflight(ctx context.Context, manifest []byte) error
	// LiveChecksum reads the recorded checksum from the live cluster (empty if
	// the resource is absent or unmanaged). A query that FAILED is an error,
	// never an empty reading — the planner turns empty into a create.
	LiveChecksum(ctx context.Context) (string, error)
	// LiveStamp reads the checksum and completed request from one resource snapshot.
	LiveStamp(ctx context.Context) (applyStamp, error)
	// LiveYAML is the live object as YAML. Empty means absent. A failed
	// query returns an error. This is used with
	// ignoreDifferences so ignored field drift is not reported.
	LiveYAML(ctx context.Context) ([]byte, error)
	// Healthy reports rollout readiness.
	Healthy(ctx context.Context) (bool, string, error)
	// Diff returns the difference between the manifest and live state.
	Diff(ctx context.Context, manifest []byte) (string, error)
	// Resources lists the live managed resources.
	Resources(ctx context.Context) ([]targetv1.Resource, error)
	// ReapTarget removes resources carrying this target's marker. Invoked only
	// when a RolloutConfig was deleted and the instance set reapOnDelete.
	ReapTarget(ctx context.Context) (removed int, err error)
}

// Target deploys to a Kubernetes cluster through a Cluster. It renders the
// desired manifest from raw YAML, a Helm chart, or a Kustomize overlay.
type Target struct {
	cl           Cluster
	run          cmdRunner // helm/kubectl renderer; injectable for tests
	ignore       []string  // json-pointers / field paths ignored in Observe/Diff
	meta         targetv1.Metadata
	reapEnabled  bool
	releaseScope *releaseManifestScope
}

// New constructs the real kubectl-backed target from config, applying the
// multi-tenant confinement policy resolved from the daemon environment. It is
// a target.Factory: the binding carries the capabilities, and this target
// knows them without asking anything, so there is nothing to fail.
func New(cfg config.Target) (*targetv1.Bound, error) {
	t, err := newTarget(cfg, security.ConfinementFromEnv(os.Getenv))
	if err != nil {
		return nil, err
	}
	return targetv1.NewBound(t, t.capabilities()), nil
}

// newTarget is the test seam: it takes an explicit confinement policy so the
// namespace allowlist and cluster confinement can be exercised without mutating
// the process environment.
func newTarget(cfg config.Target, conf security.Confinement) (*Target, error) {
	s := spec(cfg.Spec)
	if s.str("resource") == "" {
		return nil, fmt.Errorf("kubernetes: target %q: spec.resource is required (e.g. deployment/api)", cfg.Ref)
	}
	cl, err := newKubectl(s, cfg.Ref, conf)
	if err != nil {
		return nil, err
	}
	t := &Target{cl: cl, run: execRunner, ignore: parseIgnore(s), meta: meta(cfg.Ref), reapEnabled: s.boolVal("reapOnDelete")}
	if s.boolVal("releaseManifest") {
		t.releaseScope = &releaseManifestScope{namespace: s.str("namespace"), resource: s.str("resource"), chartRelease: s.str("chartRelease")}
	}
	return t, nil
}

func newWith(cl Cluster) *Target {
	return &Target{cl: cl, run: execRunner, meta: meta("kubernetes/test"), reapEnabled: true}
}

func meta(name string) targetv1.Metadata {
	return targetv1.Metadata{Kind: "kubernetes", Name: name, Version: "v1"}
}

// Metadata identifies this target.
func (t *Target) Metadata() targetv1.Metadata { return t.meta }

// capabilities is what this target can do, and it is the same answer for every
// instance: the substrate is kubectl, not configuration.
//
// NativeRollback is false because kubectl has no rollback this target could
// drive — `kubectl rollout undo` returns a Deployment to its previous
// ReplicaSet, which is not the same thing as returning a target to the
// previous desired state, and the engine already does the latter correctly.
// Saying false is what keeps it doing so.
func (t *Target) capabilities() targetv1.Capabilities {
	return targetv1.Capabilities{
		DriftDetection:    true,
		Prune:             t.reapEnabled,
		HealthObservation: true,
	}
}

// Capabilities reports what this target can do.
func (t *Target) Capabilities(ctx context.Context) (targetv1.Capabilities, error) {
	if err := targetv1.Abandoned(ctx, "Capabilities"); err != nil {
		return targetv1.Capabilities{}, err
	}
	return t.capabilities(), nil
}

// Inspect lists what is live, with the stamped checksum as the fingerprint.
func (t *Target) Inspect(ctx context.Context, req targetv1.InspectRequest) (targetv1.ObservedState, error) {
	if err := targetv1.Abandoned(ctx, "Inspect"); err != nil {
		return targetv1.ObservedState{}, err
	}
	cur, err := t.cl.LiveChecksum(ctx)
	if err != nil {
		return targetv1.ObservedState{}, clusterFailure("Inspect", "live checksum", err)
	}
	if req.FingerprintOnly {
		return targetv1.ObservedState{Fingerprint: cur}, nil
	}
	rs, err := t.cl.Resources(ctx)
	if err != nil {
		return targetv1.ObservedState{}, clusterFailure("Inspect", "resources", err)
	}
	return targetv1.ObservedState{Fingerprint: cur, Resources: rs}, nil
}

// Plan resolves the target manifest and performs the requested read-only checks.
func (t *Target) Plan(ctx context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	if err := targetv1.Abandoned(ctx, "Plan"); err != nil {
		return targetv1.PlanResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv1.PlanResult{}, err
	}
	desired := req.Desired
	if t.releaseScope != nil && t.releaseScope.chartRelease != "" && len(desired.Rendered) == 0 {
		rendered, err := t.renderReleaseChart(ctx, desired.Spec)
		if err != nil {
			kind := targetv1.KindOf(err)
			if kind == targetv1.KindInternal {
				kind = targetv1.KindInvalid
			}
			return targetv1.PlanResult{}, targetv1.Failf(kind, "Plan", err, "render verified Helm chart failed")
		}
		desired.Rendered = rendered
	}
	manifest, err := t.desired(ctx, "Plan", desired)
	if err != nil {
		return targetv1.PlanResult{}, err
	}
	res := targetv1.PlanResult{Rendered: manifest}
	if specReferencesSource(req.Desired.Spec) {
		sum := sha256.Sum256(manifest)
		res.RenderedChecksum = hex.EncodeToString(sum[:])
	}
	if req.Mode == targetv1.PlanRenderOnly {
		return res, nil
	}
	if req.Mode == targetv1.PlanFull {
		diff, err := t.diff(ctx, manifest)
		if err != nil {
			return targetv1.PlanResult{}, clusterFailure("Plan", "diff", err)
		}
		res.Diff, res.Changes = diff, strings.TrimSpace(diff) != ""
	}
	if err := t.cl.Preflight(ctx, manifest); err != nil {
		failure := clusterFailure("Plan", "preflight", err)
		switch targetv1.KindOf(failure) {
		case targetv1.KindCanceled, targetv1.KindTimeout, targetv1.KindUnavailable:
			return targetv1.PlanResult{}, failure
		}
		if req.Mode == targetv1.PlanPreflight {
			return targetv1.PlanResult{}, failure
		}
		res.Blockers = append(res.Blockers, failure.Error())
	}
	return res, nil
}

// Apply reconciles the cluster to the desired manifest. It is idempotent: when
// the stamped checksum matches AND a live diff confirms the cluster genuinely
// matches desired, it is a no-op. A matching stamp alone is not trusted — an
// out-of-band field edit (e.g. `kubectl set image`) leaves the stamp intact, so
// Apply re-applies when the diff shows drift, correcting it.
//
// The idempotency key is answered from the cluster (§9.4). A key that is
// already stamped there was stamped by the apply that converged it, so the
// same key replays that apply's result; the same key over a different desired
// state is a conflict, because guessing which of the two the caller meant is
// worse than refusing. A no-op leaves no stamp, which is right: there is
// nothing for a repeat to replay, and repeating the check reaches the same
// answer by looking rather than by remembering.
func (t *Target) Apply(ctx context.Context, req targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	if err := targetv1.Abandoned(ctx, "Apply"); err != nil {
		return targetv1.ApplyResult{}, err
	}
	if err := req.Validate(); err != nil {
		return targetv1.ApplyResult{}, err
	}
	manifest, err := t.desired(ctx, "Apply", req.Desired)
	if err != nil {
		return targetv1.ApplyResult{}, err
	}

	boundRequest := req.Desired
	boundRequest.Rendered = manifest
	encoded, err := json.Marshal(boundRequest)
	if err != nil {
		return targetv1.ApplyResult{}, clusterFailure("Apply", "encode request", err)
	}
	sum := sha256.Sum256(encoded)
	digest := hex.EncodeToString(sum[:])
	stamp, err := t.cl.LiveStamp(ctx)
	if err != nil {
		return targetv1.ApplyResult{}, clusterFailure("Apply", "read apply stamp", err)
	}
	if stamp.key == req.IdempotencyKey {
		if stamp.requestDigest != digest {
			return targetv1.ApplyResult{}, targetv1.IdempotencyConflict("Apply", req.IdempotencyKey)
		}
		return targetv1.ApplyResult{Changed: true, Detail: "replayed: this key already converged the cluster"}, nil
	}

	if stamp.checksum == req.Desired.Checksum && req.Desired.Checksum != "" {
		// Stamp matches; confirm live really equals desired before skipping.
		if diff, derr := t.cl.Diff(ctx, manifest); derr == nil && strings.TrimSpace(diff) == "" {
			return targetv1.ApplyResult{Changed: false, Detail: "cluster already at desired checksum"}, nil
		}
		// Non-empty diff (or diff unavailable): live drifted — fall through and
		// re-apply to correct it.
	}
	if err := t.cl.Apply(ctx, manifest, applyStamp{checksum: req.Desired.Checksum, key: req.IdempotencyKey, requestDigest: digest}); err != nil {
		return targetv1.ApplyResult{}, clusterFailure("Apply", "apply", err)
	}
	return targetv1.ApplyResult{Changed: true, Detail: "applied to cluster"}, nil
}

// Observe reports rollout readiness and, when requested, the live fingerprint.
func (t *Target) Observe(ctx context.Context, req targetv1.ObserveRequest) (targetv1.Observation, error) {
	if err := targetv1.Abandoned(ctx, "Observe"); err != nil {
		return targetv1.Observation{}, err
	}
	var observation targetv1.Observation
	if !req.HealthOnly {
		cur, err := t.cl.LiveChecksum(ctx)
		if err != nil {
			return targetv1.Observation{}, clusterFailure("Observe", "live checksum", err)
		}
		observation.Fingerprint = cur
	}
	healthy, reason, err := t.cl.Healthy(ctx)
	if err != nil {
		return targetv1.Observation{}, clusterFailure("Observe", "rollout readiness", err)
	}
	observation.Health = targetv1.HealthStatus{State: targetv1.HealthHealthy}
	if !healthy {
		observation.Health = targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: reason}
	}
	return observation, nil
}

// Rollback is not supported: see capabilities.
func (t *Target) Rollback(ctx context.Context, _ targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	if err := targetv1.Abandoned(ctx, "Rollback"); err != nil {
		return targetv1.RollbackResult{}, err
	}
	return targetv1.RollbackResult{}, targetv1.Unsupported("Rollback", targetv1.CapabilityNativeRollback)
}

// DetectDrift reports whether the live cluster has moved away from desired.
func (t *Target) DetectDrift(ctx context.Context, req targetv1.DriftRequest) (targetv1.DriftResult, error) {
	if err := targetv1.Abandoned(ctx, "DetectDrift"); err != nil {
		return targetv1.DriftResult{}, err
	}
	manifest, err := t.desired(ctx, "DetectDrift", req.Desired)
	if err != nil {
		return targetv1.DriftResult{}, err
	}
	diff, err := t.diff(ctx, manifest)
	if err != nil {
		return targetv1.DriftResult{}, clusterFailure("DetectDrift", "diff", err)
	}
	return targetv1.DriftResult{Drifted: diff != "", Detail: diff}, nil
}

// Prune removes resources this target marked as its own after the
// RolloutConfig itself was deleted (#154). Forwards to the cluster backend;
// kubectlCluster refuses unless reapOnDelete was set.
func (t *Target) Prune(ctx context.Context, _ targetv1.PruneRequest) (targetv1.PruneResult, error) {
	if err := targetv1.Abandoned(ctx, "Prune"); err != nil {
		return targetv1.PruneResult{}, err
	}
	if !t.reapEnabled {
		return targetv1.PruneResult{}, targetv1.Unsupported("Prune", targetv1.CapabilityPrune)
	}
	removed, err := t.cl.ReapTarget(ctx)
	if err != nil {
		return targetv1.PruneResult{}, clusterFailure("Prune", "reap", err)
	}
	return targetv1.PruneResult{Removed: removed}, nil
}

// clusterFailure keeps provider diagnostics in the error chain and uses a safe
// message for callers, including audit and logs.
func clusterFailure(op, action string, err error) error {
	kind := targetv1.KindOf(err)
	if kind == targetv1.KindInternal {
		detail := strings.ToLower(err.Error())
		switch {
		case isUnreachable(err):
			kind = targetv1.KindUnavailable
		case isReadDenied(err):
			return targetv1.Failf(targetv1.KindDenied, op, err, "%s forbidden", action)
		case strings.Contains(detail, "no matches for kind"), strings.Contains(detail, "the server could not find the requested resource"):
			kind = targetv1.KindNotFound
		case strings.Contains(detail, "(invalid)"):
			kind = targetv1.KindInvalid
		}
	}
	return targetv1.Failf(kind, op, err, "%s failed (%s)", action, kind)
}

// diff is the live difference, with spec.ignoreDifferences applied. Fields
// listed there are stripped before the emptiness check so HPA replicas and
// similar controller writes are not drift. Apply stays kubectl apply; this only
// changes whether a difference counts.
func (t *Target) diff(ctx context.Context, manifest []byte) (string, error) {
	if len(t.ignore) > 0 {
		if live, lerr := t.cl.LiveYAML(ctx); lerr == nil && strings.TrimSpace(string(live)) != "" {
			same, serr := equivalentIgnoring(live, manifest, t.ignore)
			if serr == nil && same {
				return "", nil
			}
		}
	}
	return t.cl.Diff(ctx, manifest)
}

// desired resolves the concrete manifest bytes for d. A referenced source
// (manifestFrom) carries its rendered output on the desired state; reusing
// those bytes means a rollback restores exactly what was deployed rather than
// re-resolving the pointer against files that may have changed since — which
// is the drift the checksum exists to catch. Inline manifests and the legacy
// flat keys carry no Rendered and resolve deterministically from Spec.
//
// A spec this target cannot render is malformed input, not an internal
// failure, and says so: the host retries what is unavailable and does not
// retry what is invalid.
func (t *Target) desired(ctx context.Context, op string, d targetv1.DesiredState) ([]byte, error) {
	if t.releaseScope != nil {
		if err := t.releaseScope.validate(d.Rendered); err != nil {
			return nil, targetv1.Failf(targetv1.KindInvalid, op, err, "invalid release manifest: %s", err)
		}
	}
	if len(d.Rendered) > 0 {
		return d.Rendered, nil
	}
	out, err := manifestFromSpec(ctx, d.Spec, targetv1.LocalRoot(ctx), t.run)
	if err != nil {
		if abandoned := targetv1.Abandoned(ctx, op); abandoned != nil {
			return nil, abandoned
		}
		return nil, targetv1.Failf(targetv1.KindInvalid, op, err, "render desired manifest failed")
	}
	return out, nil
}

type spec map[string]any

func (s spec) str(key string) string {
	if v, ok := s[key].(string); ok {
		return v
	}
	return ""
}

func (s spec) boolVal(key string) bool {
	b, _ := s[key].(bool)
	return b
}

// strSlice reads a list-of-strings setting. YAML decodes an untyped list as
// []any, so both shapes are accepted; anything else yields nil, which callers
// read as "unset" and fall back to their default.
func (s spec) strSlice(key string) []string {
	switch v := s[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if str, ok := e.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}
