package config

import (
	"errors"
	"regexp"
	"strings"
	"unicode"

	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

// CatalogMode controls how a typed desired-release watch responds to drift.
type CatalogMode string

const (
	CatalogOff       CatalogMode = "off"
	CatalogDetect    CatalogMode = "detect"
	CatalogAlert     CatalogMode = "alert"
	CatalogReconcile CatalogMode = "reconcile"
)

const KindDesiredRelease = "DesiredRelease"

// DesiredRelease identifies the immutable catalog release a GitOps watch tracks.
type DesiredRelease struct {
	APIVersion string             `json:"apiVersion"`
	Kind       string             `json:"kind"`
	ReleaseID  identity.ReleaseID `json:"releaseId,omitempty"`
	// Release declares the release content in Git (ADR-0010). The catalog
	// release is derived from it; a ReleaseID declared beside it must match.
	Release *DeclaredRelease `json:"release,omitempty"`
	// Workload names the reviewed Deployment an image release deploys into
	// (ADR-0012). rollopsd projects it onto the environment's binding.
	Workload *DeclaredWorkload   `json:"workload,omitempty"`
	Strategy deployment.Strategy `json:"strategy,omitempty"`
	// AutomaticRollback requests a reviewed restore to a distinct promoted baseline.
	AutomaticRollback bool `json:"automaticRollback,omitempty"`
	// ActivateAfterDeployment defers the watch until a matching scheduled deployment is promoted.
	ActivateAfterDeployment identity.DeploymentID `json:"activateAfterDeployment,omitempty"`
	// DependsOn lists target refs whose current v1 deployment must be promoted.
	DependsOn []string `json:"dependsOn,omitempty"`
	// ContinueOnFailure excludes this release from the GitOps batch preflight gate.
	ContinueOnFailure bool `json:"continueOnFailure,omitempty"`
	// ImagePolicy can advance this declaration to a registered OCI release.
	ImagePolicy *DesiredReleaseImagePolicy `json:"imagePolicy,omitempty"`
}

// ValidateDependencies checks stable target references before resolving a watch.
func ValidateDependencies(target string, refs []string) error {
	for _, ref := range refs {
		if !validTargetReference(ref) {
			return errors.New("dependency must be a non-empty target reference without whitespace")
		}
		if ref == target {
			return errors.New("target cannot depend on itself")
		}
	}
	return nil
}

// DesiredReleaseImagePolicy selects a registry candidate for a v1 GitOps watch.
type DesiredReleaseImagePolicy struct {
	Mode              string   `json:"mode"`
	Tag               string   `json:"tag,omitempty"`
	Pattern           string   `json:"pattern,omitempty"`
	AllowedRegistries []string `json:"allowedRegistries,omitempty"`
	Writeback         string   `json:"writeback,omitempty"`
}

var registryTag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

var stableImageVersion = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// IsStableImageVersion reports whether a GitOps image version is a stable semantic tag.
func IsStableImageVersion(version string) bool { return stableImageVersion.MatchString(version) }

// Validate checks the policy before any registry request or Git write.
func (p DesiredReleaseImagePolicy) Validate() error {
	switch p.Mode {
	case "digest":
		if !registryTag.MatchString(p.Tag) || p.Pattern != "" {
			return errors.New("digest image policy requires a registry tag and does not use a pattern")
		}
	case "major", "minor", "patch", "any":
		if p.Tag != "" {
			return errors.New("semantic image policy uses the current release version")
		}
		if _, err := regexp.Compile("^(?:" + p.Pattern + ")$"); err != nil {
			return errors.New("invalid image policy tag pattern")
		}
	default:
		return errors.New("unsupported desired release image policy mode")
	}
	switch p.Writeback {
	case "", WritebackPush, WritebackPullRequest:
		return nil
	default:
		return errors.New("unsupported desired release image policy writeback")
	}
}

func validTargetReference(ref string) bool {
	return ref != "" && !strings.ContainsFunc(ref, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}
