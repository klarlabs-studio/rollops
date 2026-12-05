package kubernetes

import (
	"regexp"
	"strings"
)

var (
	conditionName        = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]*[A-Za-z0-9])?$`)
	conditionDomainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

// ValidHealthCondition reports whether a condition type is a Kubernetes qualified name.
func ValidHealthCondition(condition string) bool {
	prefix, name, qualified := strings.Cut(condition, "/")
	if !qualified {
		name = prefix
	}
	if len(name) > 63 || !conditionName.MatchString(name) {
		return false
	}
	if qualified {
		if len(prefix) > 253 {
			return false
		}
		for label := range strings.SplitSeq(prefix, ".") {
			if len(label) > 63 || !conditionDomainLabel.MatchString(label) {
				return false
			}
		}
	}
	return true
}
