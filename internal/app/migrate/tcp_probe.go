package migrate

import (
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

func translateTCPProbe(health *config.HealthCheck, endpoints map[string]string) *verification.TCPProbe {
	if health == nil || health.HTTP != "" || len(health.Command) > 0 {
		return nil
	}
	address, err := config.TCPProbeAddress(health.TCP)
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
	check := verification.TCPProbe{Endpoint: name, Timeout: timeout}
	if check.Validate() != nil {
		return nil
	}
	return &check
}
