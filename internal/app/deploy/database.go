package deploy

import (
	"fmt"
	"strconv"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
)

func bindDatabaseHooks(cfg *config.Config, hooks release.DatabaseHooks) (*engine.DatabaseReview, []plan.Change, error) {
	review, err := engine.ReviewDatabase(cfg.Spec.Target.Ref, hooks)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.DatabaseCommandsEnv, err)
	}
	if review == nil {
		return nil, nil, nil
	}
	var changes []plan.Change
	if review.ForwardDigest != "" {
		changes = append(changes,
			plan.Change{Path: "database.forward.command", To: hooks.Forward.Command},
			plan.Change{Path: "database.forward.digest", To: review.ForwardDigest},
			plan.Change{Path: "database.forward.when", To: string(hooks.When)},
			plan.Change{Path: "database.forward.backward-compatible", To: strconv.FormatBool(hooks.BackwardCompatible)},
		)
	}
	if review.ReverseDigest != "" {
		changes = append(changes,
			plan.Change{Path: "database.reverse.command", To: hooks.Reverse.Command},
			plan.Change{Path: "database.reverse.digest", To: review.ReverseDigest},
		)
	}
	return review, changes, nil
}

func catalogRisk(cfg *config.Config, database *engine.DatabaseReview) engine.RiskInputs {
	input := engine.RiskFromConfig(cfg)
	input.ChangeType = "code"
	if database != nil && database.Hooks.Forward.Command != "" {
		input.ChangeType = "schema"
	}
	return input
}
