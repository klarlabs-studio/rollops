package migrate

import (
	"encoding/json"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

func ignoreDifferences(target config.Target) (string, []Loss) {
	raw, present := target.Spec["ignoreDifferences"]
	if !present {
		return "", nil
	}
	loss := []Loss{{Field: "spec.target.spec.ignoreDifferences", Reason: "supply a bounded list of JSON pointers or dotted paths"}}
	var paths []string
	switch parsed := raw.(type) {
	case []string:
		paths = parsed
	case []any:
		for _, path := range parsed {
			text, ok := path.(string)
			if !ok {
				return "", loss
			}
			paths = append(paths, text)
		}
	default:
		return "", loss
	}
	canonical, err := kubernetes.CanonicalIgnorePaths(paths)
	if err != nil {
		return "", loss
	}
	if len(canonical) == 0 {
		return "", nil
	}
	literal, err := json.Marshal(canonical)
	if err != nil {
		return "", loss
	}
	return string(literal), nil
}
