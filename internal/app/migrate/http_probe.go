package migrate

import (
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

func translateHTTPProbe(health *config.HealthCheck, endpoints map[string]string) *verification.HTTPProbe {
	if health == nil || health.TCP != "" || len(health.Command) > 0 {
		return nil
	}
	address, err := config.HTTPProbeURL(health.HTTP)
	if err != nil {
		return nil
	}
	timeout, err := time.ParseDuration(health.Timeout)
	if health.Timeout != "" && (err != nil || timeout <= 0) {
		return nil
	}
	var name string
	for candidate, configured := range endpoints {
		if configured != address {
			continue
		}
		if name != "" {
			return nil
		}
		name = candidate
	}
	check := verification.HTTPProbe{Endpoint: name, ExpectStatus: 200, Timeout: timeout}
	if check.Validate() != nil {
		return nil
	}
	return &check
}
