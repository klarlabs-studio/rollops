// Package plugin builds a pkg/target.Target backed by a third-party plugin
// subprocess that declares the "target" capability. It is a thin adapter over
// internal/pluginhost (launch, manifest, safety) plus the target tool wire.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/pluginhost"
	pub "go.klarlabs.de/rollops/pkg/plugin"
	pt "go.klarlabs.de/rollops/pkg/target"
	"go.klarlabs.de/rollops/pkg/target/rollopstargetv1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	"go.klarlabs.de/rollops/pkg/target/v1adapter"
	"go.klarlabs.de/rollops/pkg/target/v1grpc"
)

// Build constructs a plugin-backed target from a config target. The spec names
// the plugin binary and pins its sha256; the host launches it, validates the
// manifest against the safety policy, and requires a "target" capability:
//
//	target:
//	  kind: plugin
//	  ref: x/prod/exotic
//	  spec:
//	    binary: /usr/local/lib/rollops/plugins/exotic
//	    sha256: <hex of the binary>
//	    ... plugin-specific keys ...
func Build(cfg config.Target) (pt.Target, error) {
	proc, _, err := launch(cfg)
	if err != nil {
		return nil, err
	}
	return &adapter{proc: proc}, nil
}

// launch does everything up to having a verified, policy-approved plugin that
// declares the target capability: pin check, subprocess, manifest, policy. Both
// build paths need all of it, and the order matters — nothing is launched until
// the binary matches its pin, and nothing is used until the manifest clears the
// policy.
func launch(cfg config.Target) (*pluginhost.Process, pub.Manifest, error) {
	fail := func(err error) (*pluginhost.Process, pub.Manifest, error) {
		return nil, pub.Manifest{}, fmt.Errorf("plugin: target %q: %w", cfg.Ref, err)
	}

	binary, _ := cfg.Spec["binary"].(string)
	if binary == "" {
		return fail(errors.New("spec.binary is required"))
	}
	real, err := filepath.EvalSymlinks(binary)
	if err != nil {
		return fail(fmt.Errorf("resolve binary: %w", err))
	}
	pin, _ := cfg.Spec["sha256"].(string)
	if err := pluginhost.VerifyArtifact(real, pin); err != nil {
		return fail(err)
	}
	policy := pluginhost.DefaultPolicy()
	proc, err := pluginhost.Launch(context.Background(), real, policy.AllowedEnvVars)
	if err != nil {
		return fail(err)
	}
	mctx, cancel := context.WithTimeout(context.Background(), pluginhost.ManifestTimeout)
	m, err := proc.Client.Manifest(mctx)
	cancel()
	if err != nil {
		_ = proc.Close()
		return fail(err)
	}
	if err := policy.Validate(m); err != nil {
		_ = proc.Close()
		return fail(err)
	}
	if !pluginhost.HasCapability(m, pub.CapabilityTarget) {
		_ = proc.Close()
		return fail(fmt.Errorf("plugin %q does not declare the %q capability", m.Name, pub.CapabilityTarget))
	}
	return proc, m, nil
}

// BuildTyped constructs a plugin-backed typed target. A plugin that declares the
// target contract is reached over the typed service; one that does not is
// reached over the generic tool wire and adapted, so an existing generic target plugin
// keeps working without its author doing anything (ADR-0006, §9.6).
//
// Capabilities are resolved, never asserted. The plugin's declared ceiling is
// narrowed by what the bound target claims now, and the engine acts on the
// intersection — which is why this returns a *targetv1.Bound rather than a
// Target: the optional verbs are reachable only through it.
func BuildTyped(cfg config.Target) (*targetv1.Bound, error) {
	proc, m, err := launch(cfg)
	if err != nil {
		return nil, err
	}

	contract, typed := m.Contract(pub.ContractTarget)
	if typed && contract.Version != pub.ContractTargetVersion {
		_ = proc.Close()
		return nil, fmt.Errorf("plugin: target %q: plugin %q serves target contract v%d, which this host does not speak",
			cfg.Ref, m.Name, contract.Version)
	}

	meta := targetv1.Metadata{Kind: "plugin", Name: cfg.Ref, Version: m.Version}

	// Exactly one thing closes the subprocess. The legacy path reaches it through
	// the adapter, which forwards Close to the target it wraps; the typed path
	// has no such chain, so the binding carries the release step itself. Giving
	// both to either path closes the process twice, and the second close kills
	// a pid that has already been reaped — one that the kernel may since have
	// handed to somebody else.
	//
	// The release step belongs on the binding rather than on a wrapper around
	// the target, because anything in between would swallow the optional
	// capabilities the binding exists to resolve.
	var inner targetv1.Target
	var opts []targetv1.BoundOption
	if typed {
		inner = v1grpc.NewClient(rollopstargetv1.NewTargetClient(proc.Conn()), meta)
		opts = append(opts, targetv1.OnClose(proc.Close))
	} else {
		inner = v1adapter.New(&adapter{proc: proc}, meta)
	}

	cctx, cancel := context.WithTimeout(context.Background(), pluginhost.ManifestTimeout)
	claimed, err := inner.Capabilities(cctx)
	cancel()
	if err != nil {
		_ = proc.Close()
		return nil, fmt.Errorf("plugin: target %q: capabilities: %w", cfg.Ref, err)
	}

	// A legacy plugin has no ceiling because there was nowhere for its author to
	// declare one, and the adapter derives the claim from what the legacy target
	// actually implements — so there is nothing to over-claim and the claim
	// stands. That is the truthful outcome, not a gap: nothing was authorized
	// separately, so nothing is refused separately.
	if !typed {
		return targetv1.NewBound(inner, claimed, opts...), nil
	}
	ceiling, _ := targetv1.ParseCapabilities(contract.Capabilities)
	bound := targetv1.NewNarrowedBound(inner, ceiling, claimed, opts...)
	if overclaims := bound.Overclaimed(); len(overclaims) > 0 {
		slog.Warn("target capabilities exceed the plugin manifest", "target", cfg.Ref, "capabilities", overclaims)
	}
	return bound, nil
}

// adapter turns target-capability tool invocations into a pt.Target.
type adapter struct {
	proc *pluginhost.Process
}

func (a *adapter) Apply(ctx context.Context, m pt.Manifest) (pt.Result, error) {
	in, _ := json.Marshal(pub.ApplyInput{Kind: m.Kind, Spec: m.Spec, Checksum: m.Checksum})
	out, err := a.proc.Client.Invoke(ctx, pub.CapabilityTarget, pub.ToolApply, in)
	if err != nil {
		return pt.Result{}, err
	}
	var res pub.ApplyOutput
	if err := json.Unmarshal(out, &res); err != nil {
		return pt.Result{}, fmt.Errorf("plugin: apply: %w", err)
	}
	return pt.Result{Changed: res.Changed, Detail: res.Detail}, nil
}

func (a *adapter) Observe(ctx context.Context) (pt.Fingerprint, error) {
	out, err := a.proc.Client.Invoke(ctx, pub.CapabilityTarget, pub.ToolObserve, []byte("{}"))
	if err != nil {
		return pt.Fingerprint{}, err
	}
	var res pub.ObserveOutput
	if err := json.Unmarshal(out, &res); err != nil {
		return pt.Fingerprint{}, fmt.Errorf("plugin: observe: %w", err)
	}
	return pt.Fingerprint{Value: res.Value, Meta: res.Meta}, nil
}

func (a *adapter) Health(ctx context.Context) (pt.HealthStatus, error) {
	out, err := a.proc.Client.Invoke(ctx, pub.CapabilityTarget, pub.ToolHealth, []byte("{}"))
	if err != nil {
		return pt.HealthStatus{}, err
	}
	var res pub.HealthOutput
	if err := json.Unmarshal(out, &res); err != nil {
		return pt.HealthStatus{}, fmt.Errorf("plugin: health: %w", err)
	}
	state := pt.HealthState(res.State)
	switch state {
	case pt.HealthHealthy, pt.HealthDegraded, pt.HealthUnhealthy:
		return pt.HealthStatus{State: state, Reason: res.Reason}, nil
	default:
		return pt.HealthStatus{}, fmt.Errorf("plugin: invalid health state %d", res.State)
	}
}

// Close tears the plugin subprocess down.
func (a *adapter) Close() error { return a.proc.Close() }
