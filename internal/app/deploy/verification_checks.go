package deploy

import (
	"encoding/json"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
)

const (
	metricPluginDigestPath        = "verification.metric-plugin.digest"
	riskConditionDigestPath       = "policy.risk-condition.digest"
	kubernetesConditionPath       = "verification.kubernetes.condition"
	kubernetesDriftExclusionsPath = "target.kubernetes.ignoreDifferences"
	kubernetesClusterPath         = "target.kubernetes.cluster"
)

func bindPlanChecks(cfg *config.Config, envID identity.EnvironmentID, binding environment.TargetBinding) ([]plan.Change, error) {
	var changes []plan.Change
	metrics, err := bindPrometheusCheck(cfg, binding.Prometheus)
	if err != nil {
		return nil, err
	}
	if !metrics.IsZero() {
		changes = append(changes, plan.Change{Path: prometheusDigestPath, To: metrics.String()})
	}
	if check := binding.MetricPlugin; check != nil {
		a, d, err := config.ResolveMetricPluginCheck(*check, envID, cfg.Spec.Target.Ref)
		if err != nil {
			return nil, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.MetricProvidersEnv, err)
		}
		cfg.Spec.Analysis = a
		changes = append(changes, plan.Change{Path: metricPluginDigestPath, To: d.String()})
	}
	probe, err := bindHTTPProbe(cfg, binding.HTTPProbe)
	if err != nil {
		return nil, err
	}
	if !probe.IsZero() {
		changes = append(changes, plan.Change{Path: httpProbeDigestPath, To: probe.String()})
	}
	tcp, err := bindTCPProbe(cfg, binding.TCPProbe)
	if err != nil {
		return nil, err
	}
	if !tcp.IsZero() {
		changes = append(changes, plan.Change{Path: tcpProbeDigestPath, To: tcp.String()})
	}
	command, err := bindCommandCheck(cfg, binding.CommandCheck)
	if err != nil {
		return nil, err
	}
	if !command.IsZero() {
		changes = append(changes, plan.Change{Path: commandCheckDigestPath, To: command.String()})
	}
	if key := binding.ApprovalRiskCondition; key != "" {
		expr, d, err := config.ResolveRiskCondition(key)
		if err != nil {
			return nil, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.RiskConditionsEnv, err)
		}
		cfg.Spec.Risk.BoundSensitivity = expr
		changes = append(changes, plan.Change{Path: riskConditionDigestPath, To: d.String()})
	}
	if condition, _ := cfg.Spec.Target.Spec["healthCondition"].(string); cfg.Spec.Target.Kind == "kubernetes" && condition != "" {
		changes = append(changes, plan.Change{Path: kubernetesConditionPath, To: condition})
	}
	if paths, _ := cfg.Spec.Target.Spec["ignoreDifferences"].([]string); cfg.Spec.Target.Kind == "kubernetes" && len(paths) > 0 {
		encoded, err := json.Marshal(paths)
		if err != nil {
			return nil, err
		}
		changes = append(changes, plan.Change{Path: kubernetesDriftExclusionsPath, To: string(encoded)})
	}
	if alias, _ := cfg.Spec.Target.Spec["cluster"].(string); cfg.Spec.Target.Kind == "kubernetes" && alias != "" {
		uid, _ := cfg.Spec.Target.Spec["clusterNamespaceUID"].(string)
		changes = append(changes, plan.Change{Path: kubernetesClusterPath, To: alias + "/" + uid})
	}
	return changes, nil
}

func planChecksMatch(reviewed, current []plan.Change) bool {
	var reviewedCount int
	for _, change := range reviewed {
		switch change.Path {
		case prometheusDigestPath, metricPluginDigestPath, httpProbeDigestPath, tcpProbeDigestPath, commandCheckDigestPath, riskConditionDigestPath, kubernetesConditionPath, kubernetesDriftExclusionsPath, kubernetesClusterPath,
			"database.forward.command", "database.forward.digest", "database.forward.when", "database.forward.backward-compatible",
			"database.reverse.command", "database.reverse.digest":
			if reviewedCount == len(current) || change != current[reviewedCount] {
				return false
			}
			reviewedCount++
		}
	}
	return reviewedCount == len(current)
}
