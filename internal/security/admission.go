package security

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.klarlabs.de/rollops/internal/domain/provenance"
)

// ErrAdmissionNotConfigured reports an admission with nothing to trust. A
// declared release is refused rather than registered unverified (ADR-0010).
var ErrAdmissionNotConfigured = errors.New("admission is not configured (set ROLLOPS_COSIGN_KEY and ROLLOPS_PROVENANCE_BUILDERS)")

// ErrRegistryRefused reports that the registry refused to let cosign read the
// artifact, so nothing was verified. The declaration is refused all the same.
var ErrRegistryRefused = errors.New("the registry refused access")

// signatureFailure explains why cosign did not verify an artifact. A registry
// that refused access is not a bad signature: reported as one, an expired
// credential read like a tampered image (#397).
func signatureFailure(detail string) error {
	line := orUnknown(lastLine(detail))
	if registryRefused(detail) {
		return fmt.Errorf("%w, so the signature could not be checked; its credential may have expired or lack pull access: %s", ErrRegistryRefused, line)
	}
	return fmt.Errorf("signature does not verify: %s", line)
}

// registryRefused reports whether cosign's output carries a registry's refusal:
// the DENIED or UNAUTHORIZED error code of the distribution spec, or a bare
// 401 or 403 where the response had no body.
func registryRefused(detail string) bool {
	for _, marker := range []string{"DENIED:", "UNAUTHORIZED:", "status code 401", "status code 403"} {
		if strings.Contains(detail, marker) {
			return true
		}
	}
	return false
}

// DeclarationAdmission decides whether an artifact declared in Git may enter
// the catalog. It is the check that replaces a person running admin commands:
// the bytes must be signed, built by a trusted builder, and built from exactly
// the source the declaration names.
//
// The last condition is what a deploy-time gate does not check. Without it,
// anyone able to write the declaration could attach a correctly signed image
// to an unrelated commit, and the catalog would record a false provenance.
type DeclarationAdmission struct {
	Signature  CosignVerifier
	Provenance ProvenanceVerifier
	// SourceGate, when configured, must also pass. It joins its verdict to the
	// provenance commit, which admission has joined to the declaration.
	SourceGate *SourceGateVerifier
}

// Configured reports whether admission can authenticate anything and has a
// builder policy to judge it by. Provenance from any builder is not enough to
// stand in for a person.
func (a DeclarationAdmission) Configured() bool {
	return a.Provenance.Configured() && len(a.Provenance.AllowedBuilders) > 0
}

// Admit verifies the artifact at locator against the declared source and
// returns the provenance verdict.
func (a DeclarationAdmission) Admit(ctx context.Context, locator string, source provenance.SourceRevision) (string, error) {
	if !a.Configured() {
		return "", ErrAdmissionNotConfigured
	}
	if ok, detail, err := a.Signature.Verify(ctx, locator); err != nil || !ok {
		return "", signatureFailure(detail)
	}
	statements, err := a.Provenance.statements(ctx, locator)
	if err != nil {
		return "", fmt.Errorf("no verifiable provenance: %w", err)
	}
	verdict, err := a.joined(statements, source)
	if err != nil {
		return "", err
	}
	return a.gated(ctx, locator, verdict)
}

// gated applies the source gate, when one is configured, on top of a
// provenance verdict.
func (a DeclarationAdmission) gated(ctx context.Context, locator, verdict string) (string, error) {
	if a.SourceGate == nil || !a.SourceGate.Configured() {
		return verdict, nil
	}
	ok, detail, err := a.SourceGate.Verify(ctx, locator)
	if err != nil || !ok {
		return "", fmt.Errorf("source gate: %s", orUnknown(detail))
	}
	return verdict + "; " + detail, nil
}

// AdmitBuilt verifies a candidate image whose commit is not yet known and
// returns the commit its trusted build names. The build must come from
// repository and pass the source gate, as Admit requires; the commit it
// reports is what the declaration will then carry,
// and Admit re-checks the join when the declaration is reconciled.
func (a DeclarationAdmission) AdmitBuilt(ctx context.Context, locator, repository string) (revision, verdict string, err error) {
	if !a.Configured() {
		return "", "", ErrAdmissionNotConfigured
	}
	if ok, detail, err := a.Signature.Verify(ctx, locator); err != nil || !ok {
		return "", "", signatureFailure(detail)
	}
	statements, err := a.Provenance.statements(ctx, locator)
	if err != nil {
		return "", "", fmt.Errorf("no verifiable provenance: %w", err)
	}
	reason := "provenance names no build"
	for _, stmt := range statements {
		ok, detail := a.Provenance.check(stmt)
		switch {
		case !ok:
			reason = detail
		case stmt.SourceCommit() == "":
			reason = "provenance names no source commit"
		case !sameRepository(stmt.SourceURI(), repository):
			reason = fmt.Sprintf("built from %s, not the declared repository %s", orUnknown(repositoryKey(stmt.SourceURI())), repository)
		default:
			verdict, err := a.gated(ctx, locator, detail)
			if err != nil {
				return "", "", err
			}
			return stmt.SourceCommit(), verdict, nil
		}
	}
	return "", "", errors.New(reason)
}

// joined finds a statement that satisfies the provenance policy and names the
// declared commit and repository. As at deploy time, any one is enough: an
// image accumulates attestations, and a stale one must not block a good one.
func (a DeclarationAdmission) joined(statements []Statement, source provenance.SourceRevision) (string, error) {
	reason := "provenance names no build"
	for _, stmt := range statements {
		ok, detail := a.Provenance.check(stmt)
		if !ok {
			reason = detail
			continue
		}
		if commit := stmt.SourceCommit(); commit != source.Revision {
			reason = fmt.Sprintf("built from %s, not the declared %s", short(commit), short(source.Revision))
			continue
		}
		if uri := stmt.SourceURI(); uri != "" && !sameRepository(uri, source.Repository) {
			reason = fmt.Sprintf("built from %s, not the declared repository %s", repositoryKey(uri), source.Repository)
			continue
		}
		return detail, nil
	}
	return "", errors.New(reason)
}

// SourceURI returns the URI of the dependency that carries the source commit.
func (s Statement) SourceURI() string {
	for _, dep := range s.Predicate.BuildDefinition.ResolvedDependencies {
		if dep.Digest["gitCommit"] != "" {
			return dep.URI
		}
	}
	return ""
}

// sameRepository compares a provenance source URI such as
// git+https://github.com/owner/name@refs/tags/v1 with a declared repository,
// written either as a URL or as owner/name.
func sameRepository(uri, declared string) bool {
	built, want := repositoryKey(uri), repositoryKey(declared)
	if built == "" || want == "" {
		return false
	}
	if built == want {
		return true
	}
	// owner/name without a host matches the path of the built repository.
	return !strings.Contains(declared, "://") && strings.Count(want, "/") == 1 && strings.HasSuffix(built, "/"+want)
}

// repositoryKey reduces a repository reference to lowercase host/path, without
// scheme, credentials, ref or .git suffix.
func repositoryKey(ref string) string {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "git+")
	if strings.Contains(ref, "://") {
		u, err := url.Parse(ref)
		if err != nil {
			return ""
		}
		path, _, _ := strings.Cut(u.Path, "@")
		ref = u.Host + path
	} else {
		ref, _, _ = strings.Cut(ref, "@")
	}
	ref = strings.TrimSuffix(strings.Trim(ref, "/"), ".git")
	return strings.ToLower(ref)
}
