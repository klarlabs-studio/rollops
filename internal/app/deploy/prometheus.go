package deploy

import (
	"encoding/json"
	"fmt"
	"os"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

const prometheusDigestPath = "verification.prometheus.digest"

// bindPrometheusCheck reserves endpoint configuration for the Rollops operator.
// A plan reviews the exact check and endpoint through the descriptor's digest.
func bindPrometheusCheck(cfg *config.Config, check *verification.PrometheusCheck) (digest.Digest, error) {
	if check == nil {
		return digest.Digest{}, nil
	}
	endpoint, err := config.PrometheusEndpoint(os.Getenv(config.PrometheusEndpointEnv))
	if err != nil {
		return digest.Digest{}, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.PrometheusEndpointEnv, err)
	}
	cfg.Spec.Analysis = config.PrometheusAnalysis(*check, endpoint)
	descriptor, err := json.Marshal(cfg.Spec.Analysis)
	if err != nil {
		return digest.Digest{}, err
	}
	return digest.Of(descriptor), nil
}

func plannedPrometheusDigest(changes []plan.Change) string {
	for _, change := range changes {
		if change.Path == prometheusDigestPath {
			return change.To
		}
	}
	return ""
}
