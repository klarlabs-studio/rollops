// Package analysis is the generic, provider-agnostic metric-based rollout
// analysis seam (TDD Phase 2, decoupled from any specific observability stack).
// A MetricsProvider answers scalar queries; an analysis Template declares named
// metrics plus a CEL success condition over them. The Analyzer measures
// repeatedly during a canary bake and reports a typed verdict — a fourth post-deploy
// signal alongside health, smoke, and step error. It is opt-in: with no
// analysis configured, rollouts stay observability-free.
package analysis

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/cel-go/cel"

	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// MetricsProvider answers a provider-specific query with a single scalar value
// (e.g. PromQL via Prometheus, a Datadog query, a CloudWatch metric). This one
// method is the entire seam — any backend implements it.
type MetricsProvider interface {
	Query(ctx context.Context, query string) (float64, error)
}

// SeriesSample is one labelled value from a multi-series query result.
type SeriesSample struct {
	Labels map[string]string
	Value  float64
}

// SeriesProvider is an OPTIONAL capability: a MetricsProvider that can return
// every series of a query. Required when Metric.Aggregation is set, so a
// multi-series vector is reduced deliberately rather than by taking Result[0].
type SeriesProvider interface {
	QuerySeries(ctx context.Context, query string) ([]SeriesSample, error)
}

// ValidAggregation names the reductions Metric.Aggregation accepts.
var ValidAggregation = map[string]bool{
	"max": true,
	"min": true,
	"sum": true,
	"any": true, // first series, only when opted in explicitly
}

// Aggregate reduces a multi-series result to one scalar. Unknown aggregations
// and empty inputs are errors (fail closed).
func Aggregate(samples []SeriesSample, agg string) (float64, error) {
	if len(samples) == 0 {
		return 0, fmt.Errorf("analysis: aggregation %q over empty result", agg)
	}
	for _, sample := range samples {
		if !finite(sample.Value) {
			return 0, fmt.Errorf("analysis: aggregation received a non-finite sample")
		}
	}
	switch agg {
	case "any":
		return samples[0].Value, nil
	case "max":
		m := samples[0].Value
		for _, s := range samples[1:] {
			if s.Value > m {
				m = s.Value
			}
		}
		return m, nil
	case "min":
		m := samples[0].Value
		for _, s := range samples[1:] {
			if s.Value < m {
				m = s.Value
			}
		}
		return m, nil
	case "sum":
		var sum float64
		for _, s := range samples {
			sum += s.Value
		}
		return sum, nil
	default:
		return 0, fmt.Errorf("analysis: unknown aggregation %q (want max|min|sum|any)", agg)
	}
}

// Metric binds a CEL variable name to a provider query.
type Metric struct {
	Name        string // CEL variable name (e.g. "errorRate")
	Query       string // provider query string
	Aggregation string // "", or max|min|sum|any — required for intentional multi-series vectors
}

// Template declares an analysis run.
type Template struct {
	Metrics      []Metric
	Condition    string        // CEL bool over the metric names; true == healthy
	Interval     time.Duration // wait between measurements
	Count        int           // number of measurements (defaults to 1)
	FailureLimit int           // consecutive failing measurements tolerated before failing the run
}

// Analyzer evaluates a Template against a provider.
var _ verifyv1.Verifier = (*Analyzer)(nil)

type Analyzer struct {
	provider MetricsProvider
	tmpl     Template
	prog     cel.Program
}

// New compiles the template's CEL condition against its metric names.
func New(provider MetricsProvider, t Template, options ...cel.ProgramOption) (*Analyzer, error) {
	if t.Condition == "" {
		return nil, fmt.Errorf("analysis: condition is required")
	}
	if len(t.Metrics) == 0 {
		return nil, fmt.Errorf("analysis: at least one metric is required")
	}
	// Fail CLOSED at construction: Verify fails the analysis only once the
	// consecutive-failure streak EXCEEDS FailureLimit, so a FailureLimit at or
	// above the measurement count can never trip — a canary that fails every
	// sample (or whose provider errors every time) would be reported Passed.
	// Reject that impossible-to-fail configuration outright. Count defaults to 1
	// in Verify, so mirror that default here.
	count := t.Count
	if count <= 0 {
		count = 1
	}
	if t.FailureLimit >= count {
		return nil, fmt.Errorf("analysis: failureLimit (%d) must be less than count (%d); otherwise the analysis can never fail", t.FailureLimit, count)
	}
	vars := make([]cel.EnvOption, 0, len(t.Metrics)+1)
	for _, m := range t.Metrics {
		if m.Aggregation != "" && !ValidAggregation[m.Aggregation] {
			return nil, fmt.Errorf("analysis: metric %q: unknown aggregation %q (want max|min|sum|any)", m.Name, m.Aggregation)
		}
		vars = append(vars, cel.Variable(m.Name, cel.DoubleType))
	}
	// Allow `p99 < 500` (double vs int literal) — friendlier conditions.
	vars = append(vars, cel.CrossTypeNumericComparisons(true))
	env, err := cel.NewEnv(vars...)
	if err != nil {
		return nil, fmt.Errorf("analysis: build env: %w", err)
	}
	ast, iss := env.Compile(t.Condition)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("analysis: condition %q: %w", t.Condition, iss.Err())
	}
	if ast.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("analysis: condition %q must evaluate to bool", t.Condition)
	}
	prog, err := env.Program(ast, options...)
	if err != nil {
		return nil, fmt.Errorf("analysis: program: %w", err)
	}
	return &Analyzer{provider: provider, tmpl: t, prog: prog}, nil
}

// Metadata identifies the metric analysis check.
func (*Analyzer) Metadata() verifyv1.VerifierMetadata {
	return verifyv1.VerifierMetadata{Name: "analysis"}
}

// measure evaluates the condition after collecting one complete, finite sample.
func (a *Analyzer) measure(ctx context.Context) (verifyv1.Measurement, string) {
	sample := verifyv1.Measurement{ObservedAt: time.Now(), Values: make(map[string]float64, len(a.tmpl.Metrics))}
	for _, metric := range a.tmpl.Metrics {
		if ctx.Err() != nil {
			break
		}
		value, err := a.queryMetric(ctx, metric)
		if err != nil || !finite(value) {
			sample.Verdict = verifyv1.VerdictInconclusive
			return sample, fmt.Sprintf("metric %q did not yield a finite value; check the provider, query and aggregation", metric.Name)
		}
		sample.Values[metric.Name] = value
	}
	if ctx.Err() != nil {
		return sample, ""
	}
	out, _, err := a.prog.Eval(toAny(sample.Values))
	if err != nil {
		sample.Verdict = verifyv1.VerdictError
		return sample, "could not evaluate the metric condition"
	}
	sample.Verdict = verifyv1.VerdictFail
	if passed, _ := out.Value().(bool); passed {
		sample.Verdict = verifyv1.VerdictPass
	}
	return sample, ""
}

// Verify samples the configured window. The failure limit tolerates transient
// readings. Missing evidence only clears once a healthy reading follows it.
func (a *Analyzer) Verify(ctx context.Context, _ verifyv1.VerificationRequest) (res verifyv1.VerificationResult, err error) {
	res.StartedAt = time.Now()
	defer func() { res.FinishedAt = time.Now() }()
	count := max(1, a.tmpl.Count)
	nonPassing := 0
	missingReason := ""
	for i := 0; i < count; i++ {
		if i > 0 && a.tmpl.Interval > 0 {
			timer := time.NewTimer(a.tmpl.Interval)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		sample, reason := a.measure(ctx)
		if err := ctx.Err(); err != nil {
			return res, err
		}
		res.Measurements = append(res.Measurements, sample)
		switch sample.Verdict {
		case verifyv1.VerdictPass:
			nonPassing = 0
			missingReason = ""
			continue
		case verifyv1.VerdictInconclusive:
			missingReason = reason
		case verifyv1.VerdictError:
			res.Verdict, res.Reason = sample.Verdict, reason
			return res, nil
		}
		nonPassing++
		if nonPassing > a.tmpl.FailureLimit {
			if missingReason != "" {
				res.Verdict, res.Reason = verifyv1.VerdictInconclusive, missingReason
			} else {
				res.Verdict = verifyv1.VerdictFail
				res.Reason = fmt.Sprintf("condition failed %d consecutive times", nonPassing)
			}
			return res, nil
		}
	}
	if missingReason != "" {
		res.Verdict, res.Reason = verifyv1.VerdictInconclusive, missingReason
		return res, nil
	}
	res.Verdict = verifyv1.VerdictPass
	res.Reason = fmt.Sprintf("%d measurement(s)", len(res.Measurements))
	return res, nil
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// queryMetric resolves one metric to a scalar. With Aggregation set, the
// provider must expose SeriesProvider so every series is visible; without it,
// MetricsProvider.Query is used (and Prometheus rejects multi-series there).
func (a *Analyzer) queryMetric(ctx context.Context, m Metric) (float64, error) {
	if m.Aggregation == "" {
		return a.provider.Query(ctx, m.Query)
	}
	sp, ok := a.provider.(SeriesProvider)
	if !ok {
		return 0, fmt.Errorf("aggregation %q requires a series-capable metrics provider", m.Aggregation)
	}
	samples, err := sp.QuerySeries(ctx, m.Query)
	if err != nil {
		return 0, err
	}
	return Aggregate(samples, m.Aggregation)
}

func toAny(m map[string]float64) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
