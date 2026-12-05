package config

import (
	"encoding/json"
	"errors"
	"os"

	"go.klarlabs.de/rollops/internal/condition"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/name"
)

// RiskConditionsEnv names the operator's JSON map of approved CEL risk rules.
const RiskConditionsEnv = "ROLLOPS_RISK_CONDITIONS"

// RiskConditions decodes and validates the operator's registered risk rules.
func RiskConditions(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var rules map[string]string
	if len(raw) > 256*1024 || json.Unmarshal([]byte(raw), &rules) != nil || len(rules) > 32 {
		return nil, errors.New("invalid risk condition registration")
	}
	for key, expr := range rules {
		if name.Validate("risk condition", key) != nil || condition.CheckBoundedRiskExpression(expr) != nil {
			return nil, errors.New("invalid risk condition registration")
		}
	}
	return rules, nil
}

// ResolveRiskCondition returns the private rule and its reviewed digest.
func ResolveRiskCondition(key string) (string, digest.Digest, error) {
	rules, err := RiskConditions(os.Getenv(RiskConditionsEnv))
	if err != nil {
		return "", digest.Digest{}, err
	}
	expr, ok := rules[key]
	if !ok {
		return "", digest.Digest{}, errors.New("risk condition is not registered")
	}
	return expr, digest.Of([]byte(key + "\x00" + expr)), nil
}
