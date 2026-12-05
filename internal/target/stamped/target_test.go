package stamped

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestApplyInterruptedBeforeStampCanRestorePreviousPayload(t *testing.T) {
	files := map[string]string{"app": "previous bytes", "stamp": "previous"}
	missing := errors.New("missing file")
	interrupted := errors.New("interrupted stamp write")
	backend := Backend{
		NotFound: missing,
		Read: func(_ context.Context, path string) ([]byte, error) {
			data, ok := files[path]
			if !ok {
				return nil, missing
			}
			return []byte(data), nil
		},
		Write: func(_ context.Context, path string, contents []byte) error {
			if path == "stamp" && string(contents) == "next" {
				return interrupted
			}
			files[path] = string(contents)
			return nil
		},
	}
	bind := func() *Target { return New(targetv1.Metadata{Kind: "ssh"}, "app", "stamp", backend) }
	ctx := t.Context()
	req := targetv1.ApplyRequest{
		Desired:        targetv1.DesiredState{Spec: []byte("next bytes"), Checksum: "next"},
		IdempotencyKey: "deploy",
	}
	target := bind()
	if _, err := target.Apply(ctx, req); !errors.Is(err, interrupted) {
		t.Fatalf("interrupted apply = %v", err)
	}
	if _, err := target.Apply(ctx, req); targetv1.KindOf(err) != targetv1.KindConflict {
		t.Fatalf("ambiguous replay = %v, want conflict", err)
	}
	rollback := targetv1.ApplyRequest{
		Desired:        targetv1.DesiredState{Spec: []byte("previous bytes"), Checksum: "previous"},
		IdempotencyKey: "restore",
	}
	result, err := bind().Apply(ctx, rollback)
	if err != nil || !result.Changed || files["app"] != "previous bytes" || files["stamp"] != "previous" {
		t.Fatalf("rollback = %+v, %v, files = %+v", result, err, files)
	}
}

func TestImmutablePayloadDrift(t *testing.T) {
	const payload = "reviewed bytes"
	desired := targetv1.DesiredState{
		Spec: []byte(payload), Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(payload))),
	}
	for _, tc := range []struct {
		name    string
		live    string
		missing bool
		err     error
		drift   bool
	}{
		{name: "unchanged", live: payload},
		{name: "edited", live: "modified data", drift: true},
		{name: "oversized", live: "modified data with additional content", drift: true},
		{name: "deleted", missing: true, drift: true},
		{name: "unavailable", err: errors.New("private provider output")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"app": tc.live, "stamp": desired.Checksum}
			if tc.missing {
				delete(files, "app")
			}
			missing := errors.New("missing file")
			read := func(_ context.Context, path string) ([]byte, error) {
				if path == "app" && tc.err != nil {
					return nil, tc.err
				}
				data, ok := files[path]
				if !ok {
					return nil, missing
				}
				return []byte(data), nil
			}
			writes := 0
			backend := Backend{
				NotFound: missing, Read: read,
				Matches: func(ctx context.Context, path string, expected []byte) (bool, error) {
					content, err := read(ctx, path)
					return bytes.Equal(content, expected), err
				},
				Write: func(_ context.Context, path string, contents []byte) error {
					writes++
					files[path] = string(contents)
					return nil
				},
			}
			bound := New(targetv1.Metadata{Kind: "ssh"}, "app", "stamp", backend).Bind()
			out, err := bound.DetectDrift(t.Context(), targetv1.DriftRequest{Desired: desired})
			if !errors.Is(err, tc.err) || out.Drifted != tc.drift || writes != 0 {
				t.Fatalf("drift = %+v, %v, writes = %d", out, err, writes)
			}
			result, err := bound.Apply(t.Context(), targetv1.ApplyRequest{Desired: desired, IdempotencyKey: "restore"})
			if !errors.Is(err, tc.err) || result.Changed != tc.drift {
				t.Fatalf("apply = %+v, %v", result, err)
			}
			if tc.err != nil && (writes != 0 || strings.Contains(err.Error(), tc.err.Error())) {
				t.Fatalf("inconclusive apply wrote to target or returned provider diagnostics")
			}
			if tc.drift && (files["app"] != payload || files["stamp"] != desired.Checksum) {
				t.Fatal("apply did not restore the reviewed payload and stamp")
			}
		})
	}
}
