// Package deployment defines rollout strategies for deployment records and plans.
package deployment

import (
	"fmt"
	"time"
)

// Strategy names how a release is rolled out. Its parameters — step weights,
// bake times, traffic splits — belong to the environment's target binding, not
// here: two deployments run under one strategy differ in what they deploy, not
// in how the strategy is configured.
type Strategy string

const (
	StrategyRolling   Strategy = "rolling"
	StrategyCanary    Strategy = "canary"
	StrategyBlueGreen Strategy = "blue_green"
	StrategyRecreate  Strategy = "recreate"
	StrategyDirect    Strategy = "direct"
)

// Valid reports whether s is a rollout strategy the system knows. It is
// exported because a plan records the strategy it was reviewed under and has
// to check it without restating the list.
func (s Strategy) Valid() bool {
	switch s {
	case StrategyRolling, StrategyCanary, StrategyBlueGreen, StrategyRecreate, StrategyDirect:
		return true
	}
	return false
}

// CanaryStep holds delivery at a configured weight while health is checked.
type CanaryStep struct {
	Weight int
	Pause  time.Duration
}

// ValidateCanarySteps requires strictly increasing weights and an explicit
// final step so the reviewed steps match the steps the engine executes.
func ValidateCanarySteps(steps []CanaryStep) error {
	previous := 0
	for i, step := range steps {
		if step.Weight <= previous || step.Weight > 100 || step.Pause < 0 {
			return fmt.Errorf("deployment: invalid canary step %d", i+1)
		}
		previous = step.Weight
	}
	if previous != 100 {
		return fmt.Errorf("deployment: canary must end at weight 100")
	}
	return nil
}
