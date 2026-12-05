package testtarget_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type replayTarget struct {
	bare
	started chan struct{}
	release chan struct{}
	calls   chan struct{}
	err     error
}

func (r *replayTarget) Apply(ctx context.Context, _ rollout.Manifest) (targetv1.ApplyResult, error) {
	r.calls <- struct{}{}
	select {
	case r.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return targetv1.ApplyResult{}, ctx.Err()
	case <-r.release:
		return targetv1.ApplyResult{Changed: true}, r.err
	}
}

func TestConcurrentApplyReplaysOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &replayTarget{started: make(chan struct{}, 1), release: make(chan struct{}), calls: make(chan struct{}, 2)}
		a := testtarget.New(inner, meta())
		req := targetv1.ApplyRequest{Desired: desired("same"), IdempotencyKey: "dep/op"}

		results := make(chan error, 2)
		for range 2 {
			go func() {
				result, err := a.Apply(context.Background(), req)
				if err == nil && !result.Changed {
					err = errors.New("expected the original apply result")
				}
				results <- err
			}()
		}
		<-inner.started
		synctest.Wait()
		close(inner.release)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		if got := len(inner.calls); got != 1 {
			t.Fatalf("provider calls = %d, want 1", got)
		}
	})
}

func TestSameChecksumWithDifferentRenderedBytesConflicts(t *testing.T) {
	inner := &bare{}
	a := testtarget.New(inner, meta())
	req := targetv1.ApplyRequest{Desired: desired("same"), IdempotencyKey: "dep/op"}
	req.Desired.Rendered = []byte("first manifest")
	if _, err := a.Apply(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.Desired.Rendered = []byte("second manifest")
	_, err := a.Apply(t.Context(), req)
	var typed *targetv1.Error
	if !errors.As(err, &typed) || typed.Kind != targetv1.KindConflict || typed.IdempotencyKey != req.IdempotencyKey {
		t.Fatalf("Apply returned %v, want a typed replay conflict", err)
	}
	if inner.applies != 1 {
		t.Fatalf("provider calls = %d, want 1", inner.applies)
	}
}

func TestFailedApplyQuarantinesReplayAndKeepsCause(t *testing.T) {
	cause := errors.New("provider response includes private-value")
	inner := &replayTarget{release: make(chan struct{}), calls: make(chan struct{}, 2), err: cause}
	close(inner.release)
	a := testtarget.New(inner, meta())
	req := targetv1.ApplyRequest{Desired: desired("same"), IdempotencyKey: "dep/op"}
	_, err := a.Apply(t.Context(), req)
	if !errors.Is(err, cause) || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("want wrapped cause and safe message, got %v", err)
	}
	_, err = a.Apply(t.Context(), req)
	if targetv1.KindOf(err) != targetv1.KindConflict || len(inner.calls) != 1 {
		t.Fatalf("replayed failed apply: error %v, provider calls %d", err, len(inner.calls))
	}
}
