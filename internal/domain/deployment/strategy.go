// Package deployment defines rollout strategies for deployment records and plans.
package deployment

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
)

// Valid reports whether s is a rollout strategy the system knows. It is
// exported because a plan records the strategy it was reviewed under and has
// to check it without restating the list.
func (s Strategy) Valid() bool {
	switch s {
	case StrategyRolling, StrategyCanary, StrategyBlueGreen, StrategyRecreate:
		return true
	}
	return false
}
