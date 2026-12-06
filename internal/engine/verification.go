package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/cel-go/cel"

	"go.klarlabs.de/rollops/internal/analysis"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/verification"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// ErrVerificationFailed reports evidence that did not satisfy promotion.
var ErrVerificationFailed = errors.New("verification failed")

// Post-deploy gate names in VerifyReport.
const (
	GateHealth         = "health"
	GateSmoke          = "smoke"
	GateHTTP           = "http"
	GateTCP            = "tcp"
	GateAnalysis       = "analysis"
	GateFeatureFlag    = "feature-flag"
	GateGatewayTraffic = "gateway-traffic"
)

// Post-deploy gate statuses in VerifyReport.
const (
	GatePass         = string(verifyv1.VerdictPass)
	GateFail         = string(verifyv1.VerdictFail)
	GateInconclusive = string(verifyv1.VerdictInconclusive)
	GateError        = string(verifyv1.VerdictError)
	GateCancelled    = string(verifyv1.VerdictCancelled)
	GateSkipped      = "skipped"
	GateNotRun       = "not-run"
)

// GateResult is the report status and safe diagnostic for one check.
type GateResult struct {
	Gate   string `json:"gate"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// rolloutCheck adapts a check bound to an existing rollout and its config.
type rolloutCheck struct {
	name       string
	skipDetail string
	run        func(context.Context, verifyv1.VerificationRequest) (verifyv1.VerificationResult, error)
}

func (c rolloutCheck) Metadata() verifyv1.VerifierMetadata {
	return verifyv1.VerifierMetadata{Name: c.name}
}

func (c rolloutCheck) Verify(ctx context.Context, req verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
	return c.run(ctx, req)
}

type postDeployVerification struct {
	gates        []GateResult
	verdict      verifyv1.Verdict
	reason       string
	analysisNote string
}

// smokeCheckSnapshot retains the old command fields and holds admitted probes.
type smokeCheckSnapshot struct {
	config.SmokeTest
	HTTP         *config.HTTPProbe       `json:"http,omitempty"`
	TCP          *config.TCPProbe        `json:"tcp,omitempty"`
	NamedCommand *config.CommandSnapshot `json:"namedCommand,omitempty"`
}

// captureVerificationChecks saves the descriptors used for this deployment.
func captureVerificationChecks(r *rollout.Rollout, cfg *config.Config) {
	if an := cfg.Spec.Analysis; len(r.Analysis) == 0 && an != nil {
		r.Analysis, _ = json.Marshal(an)
	}
	if st := cfg.Spec.Rollback.SmokeTest; len(r.SmokeTest) == 0 && st != nil && (len(st.Command) > 0 || st.HTTP != nil || st.TCP != nil || st.NamedCommand != nil) {
		r.SmokeTest, _ = json.Marshal(smokeCheckSnapshot{SmokeTest: *st, HTTP: st.HTTP, TCP: st.TCP, NamedCommand: st.NamedCommand})
	}
}

// verifyRollout runs the same checks for automatic and manual verification.
// The smoke and analysis descriptors belong to the rollout under observation.
func (e *Engine) verifyRollout(ctx context.Context, r rollout.Rollout, additional ...rolloutCheck) (postDeployVerification, error) {
	health := rolloutCheck{name: GateHealth, run: func(ctx context.Context, req verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
		return e.verifyHealth(ctx, req.TargetRef, r.Desired)
	}}
	smoke, err := e.smokeChecks(r)
	if err != nil {
		return postDeployVerification{}, err
	}
	_, planIDErr := identity.ParsePlanID(r.ID)
	metrics, err := e.analysisCheck(r, planIDErr == nil)
	if err != nil {
		return postDeployVerification{}, err
	}
	req := verifyv1.VerificationRequest{DeploymentID: r.ID, TargetRef: r.TargetRef}
	checks := append([]rolloutCheck{health}, smoke...)
	checks = append(checks, metrics)
	return runVerification(ctx, req, append(checks, additional...)...), nil
}

func (e *Engine) smokeChecks(r rollout.Rollout) ([]rolloutCheck, error) {
	if len(r.SmokeTest) == 0 {
		return []rolloutCheck{{name: GateSmoke, skipDetail: "no smoke test configured"}}, nil
	}
	var snapshot smokeCheckSnapshot
	if err := json.Unmarshal(r.SmokeTest, &snapshot); err != nil {
		return nil, errors.New("smoke test descriptor unreadable")
	}
	var checks []rolloutCheck
	if snapshot.HTTP != nil {
		checks = append(checks, rolloutCheck{name: GateHTTP, run: func(ctx context.Context, _ verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
			return runHTTPProbe(ctx, *snapshot.HTTP)
		}})
	}
	if snapshot.TCP != nil {
		checks = append(checks, rolloutCheck{name: GateTCP, run: func(ctx context.Context, _ verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
			return runTCPProbe(ctx, *snapshot.TCP)
		}})
	}
	switch {
	case snapshot.NamedCommand != nil:
		checks = append(checks, rolloutCheck{name: GateSmoke, run: func(ctx context.Context, _ verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
			return e.verifyNamedCommand(ctx, *snapshot.NamedCommand)
		}})
	case len(snapshot.Command) > 0:
		checks = append(checks, rolloutCheck{name: GateSmoke, run: func(ctx context.Context, _ verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
			return e.verifySmoke(ctx, snapshot.SmokeTest)
		}})
	}
	return checks, nil
}

var errUnreviewedMetricPlugin = fmt.Errorf("%w: metric plugins require a reviewed v1 deployment; run rollops migrate config", ErrDeploymentState)

func usesMetricPlugin(cfg *config.Analysis) bool {
	return cfg != nil && cfg.Plugin != ""
}

func readAnalysisSnapshot(r rollout.Rollout) (*config.Analysis, error) {
	if len(r.Analysis) == 0 {
		return nil, nil
	}
	var cfg config.Analysis
	if err := json.Unmarshal(r.Analysis, &cfg); err != nil {
		return nil, errors.New("analysis descriptor unreadable")
	}
	return &cfg, nil
}

func checkUnreviewedMetricPlugin(r rollout.Rollout) error {
	cfg, err := readAnalysisSnapshot(r)
	if err != nil {
		return err
	}
	if usesMetricPlugin(cfg) {
		return errUnreviewedMetricPlugin
	}
	return nil
}

func (e *Engine) analysisCheck(r rollout.Rollout, typed bool) (rolloutCheck, error) {
	check := rolloutCheck{name: GateAnalysis, skipDetail: "no metric analysis configured"}
	cfg, err := readAnalysisSnapshot(r)
	if err != nil {
		return rolloutCheck{}, err
	}
	if usesMetricPlugin(cfg) && !typed {
		return rolloutCheck{}, errUnreviewedMetricPlugin
	}
	if cfg == nil || (!typed && !e.analysis) {
		return check, nil
	}
	check.run = func(ctx context.Context, req verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
		return e.runAnalysis(ctx, req, cfg, typed)
	}
	return check, nil
}

// runVerification retains the legacy report order. A non-passing check stops
// the run, and skipped and unreached checks supply no evidence.
func runVerification(ctx context.Context, req verifyv1.VerificationRequest, checks ...rolloutCheck) postDeployVerification {
	report := postDeployVerification{gates: make([]GateResult, 0, len(checks))}
	verdicts := make([]verifyv1.Verdict, 0, len(checks))
	passed := true
	for _, check := range checks {
		gate := GateResult{Gate: check.Metadata().Name}
		switch {
		case !passed:
			gate.Status = GateNotRun
		case check.run == nil:
			gate.Status = GateSkipped
			gate.Detail = check.skipDetail
		default:
			result := executeCheck(ctx, req, check)
			verdicts = append(verdicts, result.Verdict)
			gate.Status, gate.Detail = string(result.Verdict), result.Reason
			passed = result.Verdict == verifyv1.VerdictPass
			if !passed {
				report.reason = result.Reason
			} else if gate.Gate == GateAnalysis {
				report.analysisNote = result.Reason
			}
		}
		report.gates = append(report.gates, gate)
	}
	report.verdict = verification.Combine(verdicts)
	if len(verdicts) == 0 {
		report.reason = "no verification checks ran"
	}
	return report
}

func executeCheck(ctx context.Context, req verifyv1.VerificationRequest, check verifyv1.Verifier) verifyv1.VerificationResult {
	name := check.Metadata().Name
	if ctx.Err() != nil {
		return verificationResult(verifyv1.VerdictCancelled, name+" check cancelled")
	}
	result, err := check.Verify(ctx, req)
	switch {
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return verificationResult(verifyv1.VerdictCancelled, name+" check cancelled")
	case err != nil:
		return verificationResult(verifyv1.VerdictError, name+" check could not run")
	}
	switch result.Verdict {
	case verifyv1.VerdictPass:
		return result
	case verifyv1.VerdictFail, verifyv1.VerdictInconclusive, verifyv1.VerdictError, verifyv1.VerdictCancelled:
		if result.Reason == "" {
			result.Reason = name + " check reported " + string(result.Verdict)
		}
		return result
	default:
		return verificationResult(verifyv1.VerdictError, name+" check returned an unknown verdict")
	}
}

func verificationResult(verdict verifyv1.Verdict, reason string) verifyv1.VerificationResult {
	return verifyv1.VerificationResult{Verdict: verdict, Reason: reason}
}

func (e *Engine) verifyHealth(ctx context.Context, ref string, desired rollout.Manifest) (verifyv1.VerificationResult, error) {
	tgt, err := e.buildTarget(ctx, ref, desired)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return verifyv1.VerificationResult{}, err
		}
		return verificationResult(verifyv1.VerdictError, "health gate unavailable"), nil
	}
	defer closeTarget(tgt)
	if desired.IsStagedArtifact() {
		check, err := verifyReleaseState(ctx, tgt, desired)
		if err != nil || check.Verdict != verifyv1.VerdictPass {
			return check, err
		}
	}
	return e.verifyTargetHealth(ctx, tgt)
}

func verifyReleaseState(ctx context.Context, tgt *targetv1.Bound, desired rollout.Manifest) (verifyv1.VerificationResult, error) {
	observed, err := tgt.Inspect(ctx, targetv1.InspectRequest{FingerprintOnly: true})
	if err != nil {
		return verifyv1.VerificationResult{}, releaseObservationError(ctx, "inspect target")
	}
	if observed.Fingerprint != desired.Checksum {
		return verificationResult(verifyv1.VerdictFail, "target stamp does not match the reviewed release"), nil
	}
	drifted, err := compareReleasePayload(ctx, tgt, desired)
	if err != nil {
		return verifyv1.VerificationResult{}, err
	}
	if drifted {
		return verificationResult(verifyv1.VerdictFail, "live target differs from the reviewed release"), nil
	}
	return verificationResult(verifyv1.VerdictPass, "live target matches the reviewed release"), nil
}

func (e *Engine) verifyTargetHealth(ctx context.Context, tgt *targetv1.Bound) (verifyv1.VerificationResult, error) {
	if !tgt.Can(targetv1.CapabilityHealthObservation) {
		return verificationResult(verifyv1.VerdictInconclusive, "target does not provide health observations"), nil
	}
	status, err := e.healthWithRetry(ctx, tgt)
	if err != nil {
		return verifyv1.VerificationResult{}, err
	}
	switch status.State {
	case targetv1.HealthHealthy:
		return verificationResult(verifyv1.VerdictPass, "healthy"), nil
	case targetv1.HealthDegraded:
		return verificationResult(verifyv1.VerdictPass, "degraded"), nil
	case targetv1.HealthUnhealthy:
		return verificationResult(verifyv1.VerdictFail, "health check failed: target is unhealthy"), nil
	default:
		return verificationResult(verifyv1.VerdictInconclusive, "target health is unknown"), nil
	}
}

// healthAttempts is how many times a health check that errors is tried.
const healthAttempts = 3

// healthWithRetry asks for health, retrying only when the check returns an
// error (it could not get a verdict, e.g. the API server did not answer).
// An unhealthy verdict is returned at once. A transient error used to fail
// the gate, and a failed gate auto-rolls-back.
func (e *Engine) healthWithRetry(ctx context.Context, tgt *targetv1.Bound) (targetv1.HealthStatus, error) {
	if !tgt.Can(targetv1.CapabilityHealthObservation) {
		return targetv1.HealthStatus{}, targetv1.Unsupported("Observe", targetv1.CapabilityHealthObservation)
	}
	var (
		hs  targetv1.HealthStatus
		err error
	)
	for attempt := range healthAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return targetv1.HealthStatus{}, ctx.Err()
			case <-time.After(e.healthRetryDelay):
			}
		}
		observation, observeErr := tgt.Observe(ctx, targetv1.ObserveRequest{HealthOnly: true})
		hs, err = observation.Health, observeErr
		if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return hs, err
		}
	}
	return hs, err
}

func (e *Engine) verifySmoke(ctx context.Context, st config.SmokeTest) (verifyv1.VerificationResult, error) {
	code, err := e.smoke.Run(ctx, st.Command)
	if err != nil {
		return verifyv1.VerificationResult{}, err
	}
	if code != st.ExpectExit {
		return verificationResult(verifyv1.VerdictFail, fmt.Sprintf("smoke test exit %d (expected %d)", code, st.ExpectExit)), nil
	}
	return verificationResult(verifyv1.VerdictPass, ""), nil
}

// runAnalysis binds the configured provider and observes the deployment through
// the same verifier contract as the other post-deploy checks.
func (e *Engine) runAnalysis(ctx context.Context, req verifyv1.VerificationRequest, a *config.Analysis, typed bool) (verifyv1.VerificationResult, error) {
	provider := e.metrics
	var programOptions []cel.ProgramOption
	if typed {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Minute)
		defer cancel()
		provider = nil
		programOptions = append(programOptions, cel.CostLimit(100000))
	}
	if provider == nil {
		switch {
		case typed && usesMetricPlugin(a):
			p, err := e.metricsBuild(ctx, a)
			if err != nil {
				return verificationResult(verifyv1.VerdictError, "metric plugin unavailable"), nil
			}
			if c, ok := p.(interface{ Close() error }); ok {
				defer func() { _ = c.Close() }()
			}
			provider = p
		case a.Provider == "prometheus" && typed:
			provider = analysis.NewBoundedPrometheus(a.Address)
		case a.Provider == "prometheus":
			provider = analysis.Prometheus{Addr: a.Address}
		default:
			return verificationResult(verifyv1.VerdictError, "analysis has no configured metrics provider"), nil
		}
	}
	an, err := analysis.New(provider, a.Template(), programOptions...)
	if err != nil {
		return verificationResult(verifyv1.VerdictError, "analysis configuration is invalid"), nil
	}
	result, err := an.Verify(ctx, req)
	if typed && result.Verdict == verifyv1.VerdictInconclusive {
		result.Reason = "metrics did not yield complete, finite measurements"
	}
	if err == nil {
		prefix := string(result.Verdict)
		switch result.Verdict {
		case verifyv1.VerdictPass:
			prefix = "passed"
		case verifyv1.VerdictFail:
			prefix = "failed"
		}
		result.Reason = "analysis " + prefix + ": " + result.Reason
	}
	return result, err
}
