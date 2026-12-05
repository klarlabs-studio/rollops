package migrate

import (
	"slices"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

func translateSmokeCommand(smoke *config.SmokeTest, registrations map[string][]string) *verification.CommandCheck {
	if smoke == nil || len(smoke.Command) == 0 {
		return nil
	}
	var name string
	for candidate, args := range registrations {
		if !slices.Equal(args, smoke.Command) {
			continue
		}
		if name != "" {
			return nil
		}
		name = candidate
	}
	check := verification.CommandCheck{Command: name, ExpectExit: smoke.ExpectExit}
	if check.Validate() != nil {
		return nil
	}
	return &check
}
