package stamped

import (
	"context"
	"errors"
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
