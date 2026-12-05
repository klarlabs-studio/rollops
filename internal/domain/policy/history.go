package policy

import (
	"fmt"
	"math"
)

// RiskHistory weights recent rollback transitions for the same target ref.
// The zero value disables the signal.
type RiskHistory struct {
	Lookback    int     `yaml:"lookback,omitempty" json:"lookback,omitempty"`
	Weight      float64 `yaml:"weight,omitempty" json:"weight,omitempty"`
	MaxFailures int     `yaml:"maxFailures,omitempty" json:"maxFailures,omitempty"`
}

// Validate checks the supported v1 history inputs and wire ranges.
func (h RiskHistory) Validate() error {
	if h.Lookback < 0 || h.Lookback > math.MaxInt32 || h.MaxFailures < 0 || h.MaxFailures > math.MaxInt32 {
		return fmt.Errorf("policy: risk history counts must be non-negative 32-bit integers")
	}
	if math.IsNaN(h.Weight) || h.Weight < 0 || h.Weight > 1 {
		return fmt.Errorf("policy: risk history weight must be between zero and one")
	}
	return nil
}
