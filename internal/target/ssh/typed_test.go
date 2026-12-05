package ssh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	conformancev1 "go.klarlabs.de/rollops/pkg/conformance/v1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestTypedConformance(t *testing.T) {
	const marker = "sensitive provider diagnostics"
	desired := sample
	desired.Checksum = fmt.Sprintf("sha256:%x", sha256.Sum256(desired.Spec))
	suite := conformancev1.Suite{
		New: func() (targetv1.Target, error) {
			remote := newFakeTransport()
			remote.fail = true
			remote.healthOutput = marker
			return newWith(remote, spec{"healthCmd": "check"}, "ssh/test"), nil
		},
		Desired: desired,
		Secrets: []string{marker},
	}
	suite.Run(t)
}

func TestLegacyRolloutConfigThroughTypedTarget(t *testing.T) {
	data, err := os.ReadFile("testdata/rollops.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(data)
	if err != nil {
		t.Fatal(err)
	}
	target := cfg.Spec.Target
	if target.Kind != "ssh" {
		t.Fatalf("target kind = %q", target.Kind)
	}
	payload, err := json.Marshal(target.Spec)
	if err != nil {
		t.Fatal(err)
	}
	checksum := fmt.Sprintf("%x", sha256.Sum256(payload))
	deployPath, stampPath := "/srv/edge/api", "/srv/edge/deployed"
	remote := newFakeTransport()
	// A v1 deployment already wrote these bytes and checksum.
	remote.files[deployPath] = payload
	remote.files[stampPath] = []byte(checksum)
	newBinding := func() targetv1.Target { return newWith(remote, spec(target.Spec), target.Ref) }
	bound := newWith(remote, spec(target.Spec), target.Ref)
	ctx := t.Context()
	state, err := bound.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil || state.Fingerprint != checksum {
		t.Fatalf("legacy fingerprint = %+v, %v", state, err)
	}
	req := targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: target.Kind, Spec: payload, Checksum: checksum}, IdempotencyKey: "existing"}
	out, err := bound.Apply(ctx, req)
	if err != nil || out.Changed {
		t.Fatalf("existing v1 deployment = %+v, %v", out, err)
	}

	req = targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: target.Kind, Spec: sample.Spec, Checksum: sample.Checksum}, IdempotencyKey: "update"}
	out, err = bound.Apply(ctx, req)
	if err != nil || !out.Changed || !bytes.Equal(remote.files[deployPath], sample.Spec) || string(remote.files[stampPath]) != sample.Checksum {
		t.Fatalf("update did not write the legacy payload and stamp paths: %+v, %v", out, err)
	}
	replay, err := bound.Apply(ctx, req)
	if err != nil || replay != out {
		t.Fatalf("replay = %+v, %v, want %+v", replay, err, out)
	}
	conflicting := req
	conflicting.Desired = targetv1.DesiredState{Kind: target.Kind, Spec: payload, Checksum: checksum}
	if _, err := bound.Apply(ctx, conflicting); targetv1.KindOf(err) != targetv1.KindConflict {
		t.Fatalf("changed request with an existing key = %v, want conflict", err)
	}
	recovered, err := newBinding().Apply(ctx, req)
	if err != nil || recovered.Changed {
		t.Fatalf("fresh binding over existing stamp = %+v, %v", recovered, err)
	}
	health, err := bound.Observe(ctx, targetv1.ObserveRequest{HealthOnly: true})
	if err != nil || health.Health.State != targetv1.HealthHealthy {
		t.Fatalf("legacy health = %+v, %v", health, err)
	}
	if remote.command != "systemctl is-active edge-api" {
		t.Fatalf("health command = %q", remote.command)
	}
	if err := bound.Close(); err != nil || !remote.closed {
		t.Fatalf("Close = %v, transport released = %t", err, remote.closed)
	}
}

func TestTypedPreservesHealthCancellation(t *testing.T) {
	remote := newFakeTransport()
	remote.healthErr = context.Canceled
	bound := newWith(remote, spec{"healthCmd": "check"}, "ssh/test")
	_, err := bound.Observe(t.Context(), targetv1.ObserveRequest{HealthOnly: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Observe = %v, want cancellation", err)
	}
}

func TestTypedApplyStopsWhenStampCannotBeRead(t *testing.T) {
	remote := newFakeTransport()
	const marker = "sensitive provider diagnostics"
	remote.readErr = errors.New(marker)
	bound := newWith(remote, spec{}, "ssh/test")
	_, err := bound.Apply(t.Context(), targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: sample.Kind, Spec: sample.Spec, Checksum: sample.Checksum}, IdempotencyKey: "apply"})
	if !errors.Is(err, remote.readErr) || len(remote.files) != 0 || strings.Contains(err.Error(), marker) {
		t.Fatalf("Apply = %v, files written = %d", err, len(remote.files))
	}
}

func TestSSHKeyReadErrorRedactsPath(t *testing.T) {
	const marker = "resolved-key-path"
	_, err := authMethods(spec{"privateKeyPath": t.TempDir() + "/" + marker})
	if !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), marker) {
		t.Fatal("key read error should retain its cause and redact the supplied path")
	}
}
