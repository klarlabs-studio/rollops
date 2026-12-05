package migrate

import (
	"slices"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

func translateSmokeCommand(smoke *config.SmokeTest, registrations map[string][]string) *verification.CommandCheck {
	if smoke == nil || len(smoke.Command) == 0 {
		return nil
	}
	return translateRegisteredCommand(smoke.Command, smoke.ExpectExit, 0, registrations)
}

func translateHealthCommand(health *config.HealthCheck, registrations map[string][]string) *verification.CommandCheck {
	if health == nil || len(health.Command) == 0 || health.HTTP != "" || health.TCP != "" {
		return nil
	}
	timeout, err := time.ParseDuration(health.Timeout)
	if health.Timeout != "" && (err != nil || timeout <= 0) {
		return nil
	}
	return translateRegisteredCommand(health.Command, 0, timeout, registrations)
}

func translateRegisteredCommand(command []string, expect int, timeout time.Duration, registrations map[string][]string) *verification.CommandCheck {
	var name string
	for candidate, args := range registrations {
		if !slices.Equal(args, command) {
			continue
		}
		if name != "" {
			return nil
		}
		name = candidate
	}
	check := verification.CommandCheck{Command: name, ExpectExit: expect, Timeout: timeout}
	if check.Validate() != nil {
		return nil
	}
	return &check
}
