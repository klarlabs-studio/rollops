package migrate

import (
	"go.klarlabs.de/rollops/internal/config"
)

// specLosses reports the spec fields that have no release-model counterpart at
// all, in the order the spec declares them.
//
// Only a field that is set is reported: an absent analysis block is not
// something the translation lost.
func specLosses(s config.Spec, analysisTranslated, watchRepairs bool) []Loss {
	unrepresented := "the release model has no counterpart for this yet, so it must be " +
		"re-expressed as policy, verification or pipeline configuration"

	var losses []Loss
	add := func(set bool, field, reason string) {
		if set {
			losses = append(losses, Loss{Field: field, Reason: reason})
		}
	}

	add(s.Risk != (config.Risk{}), "spec.risk",
		"review the approval threshold and rollback history within v1 bounds, and register one matching sensitivity condition that uses portable signals in ROLLOPS_RISK_CONDITIONS")
	add(s.Rollback.HealthCheck != nil, "spec.rollback.healthCheck",
		"register a matching HTTP or TCP endpoint, or one matching command in ROLLOPS_SMOKE_COMMANDS when no separate smoke test is configured")
	add(s.Rollback.SmokeTest != nil, "spec.rollback.smokeTest",
		"register a unique matching command in ROLLOPS_SMOKE_COMMANDS or review a replacement check")
	rollbackReason := "pass --automatic-rollback true to opt in to a reviewed restore after a definitive failure"
	if watchRepairs {
		rollbackReason = "a v1 GitOps watch can explicitly restore a distinct reviewed baseline; automatic rollback during same-release repair requires review"
	}
	add(s.Rollback.Auto, "spec.rollback.auto", rollbackReason)
	add(s.Rollback.Trigger != "", "spec.rollback.trigger",
		"replace the custom trigger with a supported v1 verification check that captures the intended rollback condition")
	add(s.Rollback.Database != nil, "spec.rollback.database",
		"register the exact rollback command once for this target in ROLLOPS_DATABASE_HOOKS and review its replay contract")
	add(s.Analysis != nil && !analysisTranslated, "spec.analysis",
		"declare a bounded Prometheus check and configure ROLLOPS_PROMETHEUS_URL with the matching credential-free endpoint")
	add(s.FeatureFlags != nil, "spec.featureFlags",
		"select a provider with --feature-flag-provider, keep a SHA-256 pin, and use canary strategy for step-based exposure")
	add(s.TrafficRouting != nil, "spec.trafficRouting",
		"use the built-in Gateway API with an inline Kubernetes image canary or blue-green deployment and a route in the workload namespace and context")
	add(s.ImagePolicy != nil && s.ImagePolicy.Mode != "none", "spec.imagePolicy",
		"review a v1 DesiredRelease image policy with a pinned OCI release and a reconcile watch; keep any activation schedule separate")
	add(s.Database != nil, "spec.database",
		"register each exact migration command once for this target in ROLLOPS_DATABASE_HOOKS and review its replay contract and timeouts")
	add(s.Verification != "" && s.Verification != "detect", "spec.verification",
		"use a rolling, direct, canary, or blue-green GitOps watch")

	add(s.ContinueOnFailure, "spec.continueOnFailure", unrepresented)
	return losses
}
