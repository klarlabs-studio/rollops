package engine

import (
	"context"
	"testing"

	"go.klarlabs.de/rollops/internal/analysis"
	"go.klarlabs.de/rollops/internal/config"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

type ctxKey string

const marker ctxKey = "engine-context-marker"

// carriesMarker reports whether a context descends from the one the test passed in.
// Identity is what matters: a builder handed context.Background() instead would carry no
// marker, which is precisely the bug.
func carriesMarker(ctx context.Context) bool {
	return ctx != nil && ctx.Value(marker) == "yes"
}

func TestTheMetricsBuilderReceivesTheCallersContext(t *testing.T) {
	fake := &fakeTarget{}
	var got context.Context

	e, _ := newEngine(t, fake, WithMetricsProviderBuilder(
		func(ctx context.Context, _ *config.Analysis) (analysis.MetricsProvider, error) {
			got = ctx
			return nil, context.Canceled
		}))

	ctx := context.WithValue(context.Background(), marker, "yes")
	_, _ = e.runAnalysis(ctx, verifyv1.VerificationRequest{}, &config.Analysis{Plugin: "/nonexistent/metrics-plugin"}, false)

	if got == nil {
		t.Fatal("the metrics builder was never called")
	}
	if !carriesMarker(got) {
		t.Error("the builder was handed a context that does not descend from the caller's: " +
			"an abandoned analysis cannot then interrupt launching the metrics plugin")
	}
}
