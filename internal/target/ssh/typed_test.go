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
	pt "go.klarlabs.de/rollops/pkg/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	"go.klarlabs.de/rollops/pkg/target/v1adapter"
)

func TestV2Conformance(t *testing.T) {
	const marker = "sensitive provider diagnostics"
	suite := conformancev1.SuiteForV1(func() (pt.Target, error) {
		remote := newFakeTransport()
		remote.fail = true
		remote.healthOutput = marker
		return newWith(remote, spec{"healthCmd": "check"}), nil
	}, targetv1.Metadata{Kind: "ssh"}, targetv1.DesiredState{Kind: sample.Kind, Spec: sample.Spec, Checksum: sample.Checksum})
	suite.Secrets = []string{marker}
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
	newAdapter := func() *v1adapter.Adapter {
		return v1adapter.New(newWith(remote, spec(target.Spec)), targetv1.Metadata{Kind: target.Kind, Name: target.Ref})
	}
	adapted := newAdapter()
	ctx := t.Context()
	state, err := adapted.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil || state.Fingerprint != checksum {
		t.Fatalf("legacy fingerprint = %+v, %v", state, err)
	}
	req := targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: target.Kind, Spec: payload, Checksum: checksum}, IdempotencyKey: "existing"}
	out, err := adapted.Apply(ctx, req)
	if err != nil || out.Changed {
		t.Fatalf("existing v1 deployment = %+v, %v", out, err)
	}

	req = targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: target.Kind, Spec: sample.Spec, Checksum: sample.Checksum}, IdempotencyKey: "update"}
	out, err = adapted.Apply(ctx, req)
	if err != nil || !out.Changed || !bytes.Equal(remote.files[deployPath], sample.Spec) || string(remote.files[stampPath]) != sample.Checksum {
		t.Fatalf("update did not write the legacy payload and stamp paths: %+v, %v", out, err)
	}
	replay, err := adapted.Apply(ctx, req)
	if err != nil || replay != out {
		t.Fatalf("replay = %+v, %v, want %+v", replay, err, out)
	}
	recovered, err := newAdapter().Apply(ctx, req)
	if err != nil || recovered.Changed {
		t.Fatalf("fresh binding over existing stamp = %+v, %v", recovered, err)
	}
	health, err := adapted.Observe(ctx, targetv1.ObserveRequest{HealthOnly: true})
	if err != nil || health.Health.State != targetv1.HealthHealthy {
		t.Fatalf("legacy health = %+v, %v", health, err)
	}
	if remote.command != "systemctl is-active edge-api" {
		t.Fatalf("health command = %q", remote.command)
	}
	if err := adapted.Close(); err != nil || !remote.closed {
		t.Fatalf("Close = %v, transport released = %t", err, remote.closed)
	}
}

func TestV2PreservesHealthCancellation(t *testing.T) {
	remote := newFakeTransport()
	remote.healthErr = context.Canceled
	adapted := v1adapter.New(newWith(remote, spec{"healthCmd": "check"}), targetv1.Metadata{Kind: "ssh"})
	_, err := adapted.Observe(t.Context(), targetv1.ObserveRequest{HealthOnly: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Observe = %v, want cancellation", err)
	}
}

func TestV2ApplyStopsWhenStampCannotBeRead(t *testing.T) {
	remote := newFakeTransport()
	const marker = "sensitive provider diagnostics"
	remote.readErr = errors.New(marker)
	legacy := newWith(remote, spec{})
	_, legacyErr := legacy.Apply(t.Context(), sample)
	if !errors.Is(legacyErr, remote.readErr) || strings.Contains(legacyErr.Error(), marker) {
		t.Fatal("stamp read error should retain its cause and redact provider diagnostics")
	}
	adapted := v1adapter.New(legacy, targetv1.Metadata{Kind: "ssh"})
	_, err := adapted.Apply(t.Context(), targetv1.ApplyRequest{Desired: targetv1.DesiredState{Kind: sample.Kind, Spec: sample.Spec, Checksum: sample.Checksum}, IdempotencyKey: "apply"})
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
