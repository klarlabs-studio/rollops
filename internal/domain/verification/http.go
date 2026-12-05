package verification

import (
	"errors"
	"regexp"
	"time"
)

var probeEndpointName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// HTTPProbe names an operator-configured HTTP(S) endpoint and expects one status.
type HTTPProbe struct {
	Endpoint     string
	ExpectStatus int
	Timeout      time.Duration
}

// Validate checks the probe reference, expected status and optional timeout.
func (p HTTPProbe) Validate() error {
	if !probeEndpointName.MatchString(p.Endpoint) || p.ExpectStatus < 200 || p.ExpectStatus > 599 ||
		p.Timeout < 0 || p.Timeout > 10*time.Second {
		return errors.New("verification: invalid HTTP probe endpoint, status or timeout")
	}
	return nil
}
