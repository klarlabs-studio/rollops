package reconcile

import "go.klarlabs.de/rollops/internal/engine"

// configsForPreflightGate returns the configs whose refusal must refuse the
// whole repository tick. Targets with continueOnFailure: true are excluded —
// their failure must not block siblings (#184 escape hatch). WithoutPreflight
// remains the wholesale disable.
func configsForPreflightGate(cfgs []engine.RootedConfig) []engine.RootedConfig {
	out := make([]engine.RootedConfig, 0, len(cfgs))
	for _, c := range cfgs {
		if c.Config == nil || c.Config.Spec.ContinueOnFailure {
			continue
		}
		out = append(out, c)
	}
	return out
}
