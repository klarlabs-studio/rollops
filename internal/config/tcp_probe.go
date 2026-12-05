package config

import (
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"time"

	"go.klarlabs.de/rollops/internal/domain/verification"
)

// TCPProbeEnv names the operator's JSON map of TCP probe endpoints.
const TCPProbeEnv = "ROLLOPS_TCP_PROBES"

// TCPProbe is the resolved snapshot admitted for one deployment.
type TCPProbe struct {
	Address string        `json:"address"`
	Timeout time.Duration `json:"timeout"`
}

var tcpHostname = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$`)

// TCPProbeAddress validates a host with an explicit numeric port.
func TCPProbeAddress(raw string) (string, error) {
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return "", errors.New("verification: expected a TCP probe host and numeric port")
	}
	addr, ipErr := netip.ParseAddr(host)
	number, portErr := strconv.ParseUint(port, 10, 16)
	if (ipErr != nil && !tcpHostname.MatchString(host)) || addr.Zone() != "" || portErr != nil || number == 0 {
		return "", errors.New("verification: expected a TCP probe host and numeric port")
	}
	return net.JoinHostPort(host, strconv.FormatUint(number, 10)), nil
}

// TCPProbeEndpoints decodes and validates the operator's named endpoints.
func TCPProbeEndpoints(raw string) (map[string]string, error) {
	var endpoints map[string]string
	if err := json.Unmarshal([]byte(raw), &endpoints); err != nil || endpoints == nil {
		return nil, errors.New("verification: expected a JSON map of named TCP probe endpoints")
	}
	for name, rawAddress := range endpoints {
		if err := (verification.TCPProbe{Endpoint: name}).Validate(); err != nil {
			return nil, err
		}
		address, err := TCPProbeAddress(rawAddress)
		if err != nil {
			return nil, err
		}
		endpoints[name] = address
	}
	return endpoints, nil
}
