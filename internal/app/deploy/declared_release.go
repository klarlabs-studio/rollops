package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
)

var (
	// ErrDeclarationRefused reports a declared release that failed admission.
	// Nothing was registered.
	ErrDeclarationRefused = errors.New("declaration refused")

	// ErrDeclarationMismatch reports a declaration whose releaseId names a
	// different release than its declared content: Git would say two things.
	ErrDeclarationMismatch = errors.New("declared release ID does not match the declared release content")
)

// Annotations recording where a Git-declared release came from (ADR-0010).
// They are outside the release fingerprint; the first declaration is the record.
const (
	AnnotationDeclaredIn = "rollops.klarlabs.de/declared-in"
	AnnotationDeclaredAt = "rollops.klarlabs.de/declared-at"
	AnnotationAdmittedBy = "rollops.klarlabs.de/admitted-by"
)

// Admission verifies a declared artifact before anything is registered. It
// returns the verifier's verdict, or an error describing why the artifact is
// refused. Implementations must check that the artifact was built from source.
type Admission interface {
	Admit(ctx context.Context, locator string, source provenance.SourceRevision) (verdict string, err error)
	// AdmitBuilt verifies a registry candidate built from repository and
	// returns the commit its trusted build names.
	AdmitBuilt(ctx context.Context, locator, repository string) (revision, verdict string, err error)
}

// DeclarationOrigin is the Git location a declaration was read from.
type DeclarationOrigin struct {
	Repository string
	Path       string
	Commit     string
}

// DeclareRelease resolves a Git-declared release to its catalog record. The
// same content always resolves to the same release; new content is admitted
// by verification and registered with its artifacts in one transaction. A
// declaration holding only a releaseId is returned unchanged.
//
// authorize is called for the environment's target before any lookup that
// could lead to a write, and must enforce catalog.declare for that target.
func (s DeploymentService) DeclareRelease(ctx context.Context, envID identity.EnvironmentID, desired config.DesiredRelease,
	by identity.Principal, authorize func(config.Target) error, admission Admission, origin DeclarationOrigin) (identity.ReleaseID, error) {
	if desired.Release == nil {
		return desired.ReleaseID, nil
	}
	if err := by.Validate(); err != nil {
		return "", err
	}
	if authorize == nil {
		return "", ErrPolicyRefused
	}
	decl := *desired.Release
	if err := decl.Validate(); err != nil {
		return "", err
	}
	env, err := s.repos.Environments().Get(ctx, envID)
	if err != nil {
		return "", err
	}
	target, err := environmentTarget(env)
	if err != nil {
		return "", err
	}
	if err := authorize(target); err != nil {
		return "", err
	}
	hooks, err := decl.Database.Hooks()
	if err != nil {
		return "", err
	}
	if err := config.CheckRequiredDatabaseHook(target.Ref, hooks); err != nil {
		return "", fmt.Errorf("%w: %w", ErrDeclarationRefused, err)
	}
	if _, err := engine.ReviewDatabase(target.Ref, hooks); err != nil {
		return "", fmt.Errorf("%w: %w", ErrDeclarationRefused, err)
	}
	content := release.Release{ProjectID: env.ProjectID, Version: decl.Version, Source: declaredSource(decl), Database: hooks}
	id, err := s.findDeclared(ctx, content, decl.Artifacts)
	if err != nil {
		return "", err
	}
	if id == "" {
		id, err = s.admitAndRegister(ctx, content, decl.Artifacts, by, admission, origin)
		if err != nil {
			return "", err
		}
	}
	if desired.ReleaseID != "" && desired.ReleaseID != id {
		return "", fmt.Errorf("%w: %s declares %s", ErrDeclarationMismatch, desired.ReleaseID, id)
	}
	return id, nil
}

func (s DeploymentService) admitAndRegister(ctx context.Context, content release.Release, artifacts []config.DeclaredArtifact,
	by identity.Principal, admission Admission, origin DeclarationOrigin) (identity.ReleaseID, error) {
	if admission == nil {
		return "", fmt.Errorf("%w: admission is not configured (set ROLLOPS_COSIGN_KEY and ROLLOPS_PROVENANCE_BUILDERS)", ErrDeclarationRefused)
	}
	verdicts := make([]string, 0, len(artifacts))
	for _, a := range artifacts {
		verdict, err := admission.Admit(ctx, a.Locator, content.Source)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrDeclarationRefused, a.Role, err)
		}
		verdicts = append(verdicts, verdict)
	}
	var id identity.ReleaseID
	err := s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		// Another replica may have registered the same content since the
		// lookup outside the transaction.
		existing, err := s.findDeclared(ctx, content, artifacts)
		if err != nil || existing != "" {
			id = existing
			return err
		}
		rel, err := s.registerDeclared(ctx, content, artifacts, by)
		if err != nil {
			return err
		}
		rel.Annotations = map[string]string{
			AnnotationDeclaredIn: redactedRepository(origin.Repository) + "#" + origin.Path,
			AnnotationDeclaredAt: origin.Commit,
			AnnotationAdmittedBy: strings.Join(verdicts, "; "),
		}
		created, err := release.New(s.ids, s.clock, by, rel)
		if err != nil {
			return err
		}
		if err := s.repos.Releases().Create(ctx, created); err != nil {
			return err
		}
		id = created.ID
		return s.appendCatalogEvent(ctx, by, event.ReleaseCreated, event.AggregateRelease, string(created.ID))
	})
	return id, err
}

// registerDeclared registers each declared artifact, reusing one already
// recorded for the same digest, and returns the release to create.
func (s DeploymentService) registerDeclared(ctx context.Context, rel release.Release, artifacts []config.DeclaredArtifact,
	by identity.Principal) (release.Release, error) {
	for _, declared := range artifacts {
		d, err := declared.Digest()
		if err != nil {
			return release.Release{}, err
		}
		a, err := s.repos.Artifacts().GetByDigest(ctx, rel.ProjectID, artifact.KindOCIImage, d.String())
		if errors.Is(err, port.ErrNotFound) {
			a, err = artifact.New(s.ids, s.clock, artifact.Artifact{
				ProjectID: rel.ProjectID, Kind: artifact.KindOCIImage, Digest: d, Locator: "oci://" + declared.Locator,
			})
			if err != nil {
				return release.Release{}, err
			}
			if err := s.repos.Artifacts().Create(ctx, a); err != nil {
				return release.Release{}, err
			}
			if err := s.appendCatalogEvent(ctx, by, event.ArtifactRegistered, event.AggregateArtifact, string(a.ID)); err != nil {
				return release.Release{}, err
			}
		} else if err != nil {
			return release.Release{}, err
		}
		rel.Artifacts = append(rel.Artifacts, release.Artifact{ArtifactID: a.ID, Role: declared.Role})
	}
	return rel, nil
}

// findDeclared returns the release holding exactly the declared content, or
// "" when the catalog has none. Content identity is the release fingerprint.
func (s DeploymentService) findDeclared(ctx context.Context, candidate release.Release, artifacts []config.DeclaredArtifact) (identity.ReleaseID, error) {
	for _, declared := range artifacts {
		d, err := declared.Digest()
		if err != nil {
			return "", err
		}
		a, err := s.repos.Artifacts().GetByDigest(ctx, candidate.ProjectID, artifact.KindOCIImage, d.String())
		if errors.Is(err, port.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		candidate.Artifacts = append(candidate.Artifacts, release.Artifact{ArtifactID: a.ID, Role: declared.Role})
	}
	matches, err := s.repos.Releases().FindByFingerprint(ctx, candidate.ProjectID, candidate.Fingerprint().String())
	if err != nil {
		return "", err
	}
	if len(matches) > 0 { // ordered by id, so the first registration wins
		return matches[0].ID, nil
	}
	return "", nil
}

func (s DeploymentService) appendCatalogEvent(ctx context.Context, by identity.Principal, kind event.Type,
	aggregate event.AggregateType, id string) error {
	e, err := event.New(s.ids, s.clock, by, event.Event{Type: kind, AggregateType: aggregate, AggregateID: id})
	if err != nil {
		return err
	}
	_, err = s.repos.Events().Append(ctx, e)
	return err
}

func declaredSource(decl config.DeclaredRelease) provenance.SourceRevision {
	return provenance.SourceRevision{Provider: decl.Source.Provider, Repository: decl.Source.Repository, Revision: decl.Source.Revision}
}

// environmentTarget resolves the single target an environment binds, without
// needing a release, so a declaration can be authorized before it exists.
func environmentTarget(env environment.Environment) (config.Target, error) {
	if len(env.Targets) != 1 {
		return config.Target{}, ErrUnsupportedPlan
	}
	binding := env.Targets[0]
	ref, ok := bindingRef(binding)
	if !ok {
		return config.Target{}, ErrUnsupportedPlan
	}
	return config.Target{Kind: binding.Driver, Ref: ref, Env: EnvironmentStage(env)}, nil
}

// redactedRepository drops credentials a remote URL may carry, so they never
// reach an annotation (INV-012).
func redactedRepository(remote string) string {
	u, err := url.Parse(remote)
	if err != nil || u.User == nil {
		return remote
	}
	u.User = nil
	return u.String()
}
