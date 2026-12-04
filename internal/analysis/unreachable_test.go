package analysis

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// errAfter answers the first n queries per metric, then errors as an
// unreachable Prometheus does.
type errAfter struct {
	n     int
	calls map[string]int
}

func (p *errAfter) Query(_ context.Context, q string) (float64, error) {
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	p.calls[q]++
	if p.calls[q] > p.n {
		return 0, errors.New("dial tcp prometheus:9090: connect: connection refused")
	}
	return 0.01, nil
}

// Errors within the failure limit at the end of the run passed the analysis
// and promoted the rollout, though the last thing rollops knew about the
// canary was that it could not measure it.
func TestAnalyzer_TrailingErrorsFail(t *testing.T) {
	a := newAnalyzer(t, &errAfter{n: 1}, Template{
		Metrics: []Metric{{Name: "errorRate", Query: "err"}}, Condition: "errorRate < 0.05", Count: 3, FailureLimit: 2,
	})
	r := verifyAnalysis(t, a)
	if r.Verdict != verifyv1.VerdictInconclusive {
		t.Fatal("analysis passed although its last measurements could not be taken")
	}
	if !strings.Contains(r.Reason, "did not yield a finite value") {
		t.Errorf("reason = %q; want a safe missing-data diagnostic", r.Reason)
	}
}

func TestAnalyzer_NoSuccessfulMeasurementFails(t *testing.T) {
	a := newAnalyzer(t, &errAfter{n: 0}, Template{
		Metrics: []Metric{{Name: "errorRate", Query: "err"}}, Condition: "errorRate < 0.05", Count: 3, FailureLimit: 2,
	})
	if r := verifyAnalysis(t, a); r.Verdict != verifyv1.VerdictInconclusive {
		t.Fatal("analysis passed without a single measurement")
	}
}

// An error in the middle that recovers is still tolerated.
func TestAnalyzer_RecoveredErrorPasses(t *testing.T) {
	p := &flaky{failAt: 1}
	a := newAnalyzer(t, p, Template{
		Metrics: []Metric{{Name: "errorRate", Query: "err"}}, Condition: "errorRate < 0.05", Count: 3, FailureLimit: 1,
	})
	if r := verifyAnalysis(t, a); r.Verdict != verifyv1.VerdictPass {
		t.Fatalf("a recovered transient error must be tolerated; reason=%q", r.Reason)
	}
}

// flaky errors on measurement failAt (0-based) for every metric.
type flaky struct {
	failAt int
	highAt int
	calls  map[string]int
}

func (p *flaky) Query(_ context.Context, q string) (float64, error) {
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	i := p.calls[q]
	p.calls[q]++
	if i == p.failAt {
		return 0, errors.New("timeout")
	}
	if p.highAt > 0 && i == p.highAt {
		return 0.2, nil
	}
	return 0.01, nil
}

func TestAnalyzer_MissingSampleThenUnhealthyIsNotRecovery(t *testing.T) {
	p := &flaky{failAt: 1, highAt: 2}
	a := newAnalyzer(t, p, Template{
		Metrics: []Metric{{Name: "errorRate", Query: "err"}}, Condition: "errorRate < 0.05",
		Count: 3, FailureLimit: 2,
	})
	if r := verifyAnalysis(t, a); r.Verdict != verifyv1.VerdictInconclusive {
		t.Fatal("an error followed by no healthy sample should not clear the missing evidence")
	}
}

func TestAnalyzer_CancellationInterruptsSamplingInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &errAfter{n: 2}
		a := newAnalyzer(t, provider, Template{
			Metrics: []Metric{{Name: "errorRate", Query: "err"}}, Condition: "errorRate < 0.05",
			Count: 2, Interval: time.Hour,
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := a.Verify(ctx, verifyv1.VerificationRequest{})
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Verify = %v; want cancellation", err)
		}
		if n := provider.calls["err"]; n != 1 {
			t.Fatalf("queries = %d, want one query before cancellation", n)
		}
	})
}
