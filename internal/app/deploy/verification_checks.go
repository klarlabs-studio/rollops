package deploy

import (
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/plan"
)

func bindVerificationChecks(cfg *config.Config, binding environment.TargetBinding) ([]plan.Change, error) {
	var changes []plan.Change
	metrics, err := bindPrometheusCheck(cfg, binding.Prometheus)
	if err != nil {
		return nil, err
	}
	if !metrics.IsZero() {
		changes = append(changes, plan.Change{Path: prometheusDigestPath, To: metrics.String()})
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
	return changes, nil
}

func verificationChecksMatch(reviewed, current []plan.Change) bool {
	var reviewedCount int
	for _, change := range reviewed {
		switch change.Path {
		case prometheusDigestPath, httpProbeDigestPath, tcpProbeDigestPath, commandCheckDigestPath:
			if reviewedCount == len(current) || change != current[reviewedCount] {
				return false
			}
			reviewedCount++
		}
	}
	return reviewedCount == len(current)
}
