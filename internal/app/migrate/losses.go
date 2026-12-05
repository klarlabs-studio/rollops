package migrate

import (
	"go.klarlabs.de/rollops/internal/config"
)

// specLosses reports the spec fields that have no release-model counterpart at
// all, in the order the spec declares them.
//
// Only a field that is set is reported: an absent analysis block is not
// something the translation lost.
func specLosses(s config.Spec, analysisTranslated bool) []Loss {
	unrepresented := "the release model has no counterpart for this yet, so it must be " +
		"re-expressed as policy, verification or pipeline configuration"

	var losses []Loss
	add := func(set bool, field, reason string) {
		if set {
			losses = append(losses, Loss{Field: field, Reason: reason})
		}
	}

	add(s.Risk != (config.Risk{}), "spec.risk",
		"v1 supports a numeric approval threshold greater than zero and at most one; review a replacement for sensitivity conditions and history weighting")
	add(s.Rollback.HealthCheck != nil, "spec.rollback.healthCheck",
		"register a matching HTTP or TCP endpoint, or one matching command in ROLLOPS_SMOKE_COMMANDS when no separate smoke test is configured")
	add(s.Rollback.SmokeTest != nil, "spec.rollback.smokeTest",
		"register a unique matching command in ROLLOPS_SMOKE_COMMANDS or review a replacement check")
	remaining := s.Rollback
	remaining.HealthCheck = nil
	remaining.SmokeTest = nil
	rollbackReason := "review custom rollback triggers and database hooks separately from the target's health check"
	if remaining.Auto {
		rollbackReason = "for a rollout without full GitOps verification, --automatic-rollback true opts in to a reviewed restore after a definitive failure"
	}
	add(remaining != (config.Rollback{}), "spec.rollback", rollbackReason)
	add(s.Analysis != nil && !analysisTranslated, "spec.analysis",
		"declare a bounded Prometheus check and configure ROLLOPS_PROMETHEUS_URL with the matching credential-free endpoint")
	add(s.FeatureFlags != nil, "spec.featureFlags", unrepresented)
	add(s.TrafficRouting != nil, "spec.trafficRouting", unrepresented)
	add(s.ImagePolicy != nil && s.ImagePolicy.Mode != "none", "spec.imagePolicy",
		"image automation resolves what to deploy, which the release model settles "+
			"by registering an artifact instead")
	add(s.Database != nil, "spec.database", unrepresented)
	add(len(s.DependsOn) > 0, "spec.dependsOn",
		"ordering between rollouts is a pipeline concern, which is phase two")
	add(s.Verification != "" && s.Verification != "detect", "spec.verification",
		"v1 GitOps drift repair uses rolling plans without a scheduled start, and always checks target drift when supported")

	add(s.ContinueOnFailure, "spec.continueOnFailure", unrepresented)
	return losses
}
