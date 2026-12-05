package deploy

import (
	"fmt"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

const commandCheckDigestPath = "verification.command.digest"

func bindCommandCheck(cfg *config.Config, check *verification.CommandCheck) (digest.Digest, error) {
	if check == nil {
		return digest.Digest{}, nil
	}
	normalized := *check
	if normalized.Timeout == 0 {
		normalized.Timeout = 10 * time.Second
	}
	_, d, err := config.ResolveSmokeCommand(normalized)
	if err != nil {
		return digest.Digest{}, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.SmokeCommandsEnv, err)
	}
	if cfg.Spec.Rollback.SmokeTest == nil {
		cfg.Spec.Rollback.SmokeTest = &config.SmokeTest{}
	}
	cfg.Spec.Rollback.SmokeTest.NamedCommand = &config.CommandSnapshot{Check: normalized, Digest: d.String()}
	return d, nil
}
