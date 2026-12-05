package kubernetes

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
)

const (
	maxIgnorePaths     = 32
	maxIgnorePathBytes = 256
)

var ignorePointerEscapes = strings.NewReplacer("~0", "", "~1", "")

// CanonicalIgnorePaths validates the bounded JSON pointers or dotted paths
// accepted by a reviewed Kubernetes target binding.
func CanonicalIgnorePaths(paths []string) ([]string, error) {
	if len(paths) > maxIgnorePaths {
		return nil, errors.New("too many Kubernetes drift exclusions")
	}
	canonical := slices.Clone(paths)
	for _, path := range canonical {
		if !validIgnorePath(path) {
			return nil, errors.New("invalid Kubernetes drift exclusion")
		}
	}
	slices.Sort(canonical)
	return slices.Compact(canonical), nil
}

// DecodeIgnorePaths decodes the JSON array stored in a catalog config literal.
func DecodeIgnorePaths(literal string) ([]string, error) {
	var paths []string
	if len(literal) > maxIgnorePaths*(maxIgnorePathBytes+3)+2 ||
		json.Unmarshal([]byte(literal), &paths) != nil || paths == nil {
		return nil, errors.New("expected a JSON array of Kubernetes drift exclusions")
	}
	return CanonicalIgnorePaths(paths)
}

func validIgnorePath(path string) bool {
	if path == "" || len(path) > maxIgnorePathBytes || strings.TrimSpace(path) != path ||
		strings.ContainsFunc(path, unicode.IsControl) {
		return false
	}
	if strings.HasPrefix(path, "/") {
		for _, part := range strings.Split(path[1:], "/") {
			if part == "" || strings.Contains(ignorePointerEscapes.Replace(part), "~") {
				return false
			}
		}
		return true
	}
	return !strings.HasPrefix(path, ".") && !strings.HasSuffix(path, ".") && !strings.Contains(path, "..")
}
