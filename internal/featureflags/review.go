package featureflags

import (
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/pkg/plugin"
)

// Review binds one flag and its observed exposure to an exact catalog plan.
// Local executable paths and provider credentials are absent from this state.
type Review struct {
	Control       deployment.FeatureFlag `json:"control"`
	EnvironmentID identity.EnvironmentID `json:"environmentId"`
	Registration  string                 `json:"registration"`
	Baseline      plugin.FlagSnapshot    `json:"baseline"`
}
