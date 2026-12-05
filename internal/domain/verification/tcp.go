package verification

import (
	"errors"
	"time"
)

// TCPProbe checks whether a named, operator-configured TCP service accepts a connection.
type TCPProbe struct {
	Endpoint string
	Timeout  time.Duration
}

// Validate checks the probe reference and optional timeout.
func (p TCPProbe) Validate() error {
	if !probeEndpointName.MatchString(p.Endpoint) || p.Timeout < 0 || p.Timeout > 10*time.Second {
		return errors.New("verification: invalid TCP probe endpoint or timeout")
	}
	return nil
}
