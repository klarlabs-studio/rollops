package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"go.klarlabs.de/rollops/internal/domain/digest"
)

// DeclaredRelease is release content declared in Git (ADR-0010). The catalog
// derives its artifact and release records from it, so Git — not the
// database — holds what should be deployed.
type DeclaredRelease struct {
	Version   string             `json:"version"`
	Source    DeclaredSource     `json:"source"`
	Artifacts []DeclaredArtifact `json:"artifacts"`
	Database  *DeclaredDatabase  `json:"database,omitempty"`
}

// DeclaredSource is the commit the release was built from.
type DeclaredSource struct {
	Provider   string `json:"provider"`
	Repository string `json:"repository"`
	Revision   string `json:"revision"`
}

// DeclaredArtifact names one artifact by an immutable, digest-pinned locator.
// The digest is the locator's pin rather than a separate field, so the two
// can never disagree.
type DeclaredArtifact struct {
	Role    string `json:"role"`
	Kind    string `json:"kind"`
	Locator string `json:"locator"`
}

// DeclaredSourceProvider is the only provider a declaration may name: it is
// the provider whose revisions are checked as full object ids.
const DeclaredSourceProvider = "git"

// DeclaredArtifactKind is the only kind admission is defined for (ADR-0010 §1).
const DeclaredArtifactKind = "oci-image"

const maxDeclaredArtifacts = 16

var (
	declaredRole     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	gitObjectID      = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	declaredLocator  = regexp.MustCompile(`^[a-z0-9.-]+(?::[0-9]+)?/[a-z0-9._/-]+(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@(sha256:[0-9a-f]{64})$`)
	errNotPinned     = errors.New("artifact locator must be pinned as <registry>/<repository>@sha256:<64 hex>")
	errLocatorScheme = errors.New("artifact locator must not carry a scheme")
)

// Validate checks the declaration before any registry request or catalog write.
func (d DeclaredRelease) Validate() error {
	if !boundedToken(d.Version, 128) {
		return errors.New("declared release needs a version without whitespace")
	}
	if d.Source.Provider != DeclaredSourceProvider {
		return fmt.Errorf("declared release source provider must be %q", DeclaredSourceProvider)
	}
	if !boundedToken(d.Source.Repository, 512) {
		return errors.New("declared release needs a source repository")
	}
	if !gitObjectID.MatchString(d.Source.Revision) {
		return errors.New("declared release source revision must be a full git commit id")
	}
	if len(d.Artifacts) == 0 || len(d.Artifacts) > maxDeclaredArtifacts {
		return fmt.Errorf("declared release needs 1 to %d artifacts", maxDeclaredArtifacts)
	}
	roles := make(map[string]struct{}, len(d.Artifacts))
	for i, a := range d.Artifacts {
		if err := a.validate(); err != nil {
			return fmt.Errorf("declared artifact %d: %w", i, err)
		}
		if _, dup := roles[a.Role]; dup {
			return fmt.Errorf("declared artifact %d: duplicate role %q", i, a.Role)
		}
		roles[a.Role] = struct{}{}
	}
	_, err := d.Database.Hooks()
	return err
}

func (a DeclaredArtifact) validate() error {
	if !declaredRole.MatchString(a.Role) {
		return errors.New("role must be lowercase letters, digits and dashes")
	}
	if a.Kind != DeclaredArtifactKind {
		return fmt.Errorf("kind must be %q", DeclaredArtifactKind)
	}
	if strings.Contains(a.Locator, "://") {
		return errLocatorScheme
	}
	_, err := a.Digest()
	return err
}

// Digest returns the digest the locator is pinned to.
func (a DeclaredArtifact) Digest() (digest.Digest, error) {
	m := declaredLocator.FindStringSubmatch(a.Locator)
	if m == nil {
		return digest.Digest{}, errNotPinned
	}
	d, err := digest.Parse(m[1])
	if err != nil {
		return digest.Digest{}, errNotPinned
	}
	return d, nil
}

func boundedToken(s string, limit int) bool {
	return s != "" && len(s) <= limit && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}
