package deploy

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

const tcpProbeDigestPath = "verification.tcp.digest"

func bindTCPProbe(cfg *config.Config, check *verification.TCPProbe) (digest.Digest, error) {
	if check == nil {
		return digest.Digest{}, nil
	}
	if err := check.Validate(); err != nil {
		return digest.Digest{}, err
	}
	endpoints, err := config.TCPProbeEndpoints(os.Getenv(config.TCPProbeEnv))
	if err != nil {
		return digest.Digest{}, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.TCPProbeEnv, err)
	}
	address, ok := endpoints[check.Endpoint]
	if !ok {
		return digest.Digest{}, fmt.Errorf("%w: the TCP probe endpoint is not registered", ErrUnsupportedPlan)
	}
	timeout := check.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	probe := &config.TCPProbe{Address: address, Timeout: timeout}
	if cfg.Spec.Rollback.SmokeTest == nil {
		cfg.Spec.Rollback.SmokeTest = &config.SmokeTest{}
	}
	cfg.Spec.Rollback.SmokeTest.TCP = probe
	descriptor, err := json.Marshal(probe)
	if err != nil {
		return digest.Digest{}, err
	}
	return digest.Of(descriptor), nil
}
