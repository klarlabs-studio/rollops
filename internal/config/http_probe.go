package config

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/domain/verification"
)

// HTTPProbeEnv names the operator's JSON map of HTTP probe endpoints.
const HTTPProbeEnv = "ROLLOPS_HTTP_PROBES"

// HTTPProbe is the resolved snapshot admitted for one deployment.
type HTTPProbe struct {
	URL          string        `json:"url"`
	ExpectStatus int           `json:"expectStatus"`
	Timeout      time.Duration `json:"timeout"`
}

// HTTPProbeURL validates an exact credential-free HTTP(S) URL.
func HTTPProbeURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || strings.ContainsAny(raw, "?#") {
		return "", errors.New("verification: expected a credential-free HTTP(S) probe URL")
	}
	return u.String(), nil
}

// HTTPProbeEndpoints decodes and validates the operator's named endpoints.
func HTTPProbeEndpoints(raw string) (map[string]string, error) {
	var endpoints map[string]string
	if err := json.Unmarshal([]byte(raw), &endpoints); err != nil || endpoints == nil {
		return nil, errors.New("verification: expected a JSON map of named HTTP probe endpoints")
	}
	for name, rawURL := range endpoints {
		if err := (verification.HTTPProbe{Endpoint: name, ExpectStatus: 200}).Validate(); err != nil {
			return nil, err
		}
		address, err := HTTPProbeURL(rawURL)
		if err != nil {
			return nil, err
		}
		endpoints[name] = address
	}
	return endpoints, nil
}
