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

const httpProbeDigestPath = "verification.http.digest"

func bindHTTPProbe(cfg *config.Config, check *verification.HTTPProbe) (digest.Digest, error) {
	if check == nil {
		return digest.Digest{}, nil
	}
	if err := check.Validate(); err != nil {
		return digest.Digest{}, err
	}
	endpoints, err := config.HTTPProbeEndpoints(os.Getenv(config.HTTPProbeEnv))
	if err != nil {
		return digest.Digest{}, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.HTTPProbeEnv, err)
	}
	address, ok := endpoints[check.Endpoint]
	if !ok {
		return digest.Digest{}, fmt.Errorf("%w: the HTTP probe endpoint is not registered", ErrUnsupportedPlan)
	}
	timeout := check.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	probe := &config.HTTPProbe{URL: address, ExpectStatus: check.ExpectStatus, Timeout: timeout}
	cfg.Spec.Rollback.SmokeTest = &config.SmokeTest{HTTP: probe}
	descriptor, err := json.Marshal(probe)
	if err != nil {
		return digest.Digest{}, err
	}
	return digest.Of(descriptor), nil
}
