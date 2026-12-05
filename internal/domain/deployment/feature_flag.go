package deployment

import (
	"errors"
	"regexp"

	"go.klarlabs.de/rollops/internal/domain/name"
)

// FlagTiming selects the stages at which the reviewed flag may change.
type FlagTiming string

const (
	FlagAtStep    FlagTiming = "step"
	FlagAtPromote FlagTiming = "promote"
	FlagAtBoth    FlagTiming = "both"
)

// FeatureFlag identifies a flag managed alongside a deployment. Provider
// names a local, pinned registration. Credentials remain with the provider.
type FeatureFlag struct {
	Provider    string     `json:"provider"`
	Key         string     `json:"key"`
	Environment string     `json:"environment"`
	At          FlagTiming `json:"at"`
}

var flagIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Validate restricts flags to explicit, display-safe identifiers and stages.
func (f FeatureFlag) Validate() error {
	if name.Validate("feature flag provider", f.Provider) != nil {
		return errors.New("deployment: invalid feature flag provider name")
	}
	if !flagIdentifier.MatchString(f.Key) || !flagIdentifier.MatchString(f.Environment) {
		return errors.New("deployment: feature flag requires a key and environment identifier")
	}
	switch f.At {
	case FlagAtStep, FlagAtPromote, FlagAtBoth:
		return nil
	default:
		return errors.New("deployment: feature flag timing must be step, promote or both")
	}
}
