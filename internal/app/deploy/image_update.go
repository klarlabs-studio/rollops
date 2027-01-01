package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/imageupdate"
)

// ErrImageReleaseRequired refuses image automation for a declaration whose
// release does not deploy an OCI image, such as a cutover manifest bundle.
// Waiting cannot fix it: the declaration must change.
var ErrImageReleaseRequired = errors.New("image automation requires an OCI image release")

// ImageCandidate is a registry observation that can be matched against the catalog.
type ImageCandidate struct {
	Digest  digest.Digest
	Version string // set for semantic version selection
}

// ResolveDesiredImageRelease matches a registry observation to an existing
// immutable release for the same project and OCI repository.
func (s DeploymentService) ResolveDesiredImageRelease(ctx context.Context, envID identity.EnvironmentID, desired config.DesiredRelease,
	authorize func(config.Target) error, resolve func(repository, version string, current digest.Digest) (ImageCandidate, error)) (identity.ReleaseID, bool, error) {
	res, err := s.resolveDesiredImage(ctx, envID, desired, authorize, resolve)
	return res.release.ID, res.changed, err
}

// ImageStatus is what image automation found for a declaration.
type ImageStatus string

const (
	ImageCurrent  ImageStatus = "current"  // the registry offers nothing newer
	ImageAwaiting ImageStatus = "awaiting" // a newer image exists, but nothing can declare it
	ImageProposed ImageStatus = "proposed" // Desired is the declaration to write to Git
)

// ImageProposal is the declaration image automation would write to Git.
type ImageProposal struct {
	Status  ImageStatus
	Desired config.DesiredRelease
	// Verdict is the admission verdict for a newly declared release.
	Verdict string
	// AwaitingReason explains why a newer image needs a person to act.
	AwaitingReason string
	// DatabaseHooksChanged marks a move to a catalog ID with different hooks.
	DatabaseHooksChanged bool
}

// ProposeDesiredImage turns a newer registry image into the declaration to
// write to Git (ADR-0010 §4). A candidate the catalog already holds keeps the
// declaration's form; a new one is admitted against its provenance and
// declared by content. Nothing is registered here: the merge is the gate, and
// registration happens when the merged declaration is reconciled.
func (s DeploymentService) ProposeDesiredImage(ctx context.Context, envID identity.EnvironmentID, desired config.DesiredRelease,
	authorize func(config.Target) error, resolve func(repository, version string, current digest.Digest) (ImageCandidate, error),
	admission Admission) (ImageProposal, error) {
	res, err := s.resolveDesiredImage(ctx, envID, desired, authorize, resolve)
	if err != nil || !res.changed {
		return ImageProposal{Status: ImageCurrent, Desired: desired}, err
	}
	if res.current.Database.BackwardCompatible {
		return ImageProposal{Status: ImageAwaiting, Desired: desired,
			AwaitingReason: "the current release asserts a backward-compatible migration; only a person can confirm compatibility for the next release"}, nil
	}
	database := config.DeclareDatabase(res.current.Database)
	if desired.Release != nil {
		hooks, err := desired.Release.Database.Hooks()
		if err != nil || hooks != res.current.Database {
			return ImageProposal{}, ErrDeclarationMismatch
		}
		database = desired.Release.Database
	}
	version := res.current.Version
	if res.candidate.Version != "" {
		version = strings.TrimPrefix(res.candidate.Version, "v")
	}
	hooks := res.current.Database
	if res.release.ID != "" {
		version, hooks = res.release.Version, res.release.Database
	}
	await := func(reason string) (ImageProposal, error) {
		return ImageProposal{Status: ImageAwaiting, Desired: desired,
			AwaitingReason: fmt.Sprintf("release version %q: %s", version, reason)}, nil
	}
	if err := config.CheckRequiredDatabaseHook(res.targetRef, hooks); err != nil {
		return await(err.Error())
	}
	hooksChanged := hooks != res.current.Database
	if desired.Release != nil && hooksChanged {
		return await("database hooks differ from the current declaration")
	}
	if _, err := engine.ReviewDatabase(res.targetRef, hooks); err != nil {
		return await(err.Error())
	}

	next := desired
	if res.release.ID != "" {
		if desired.Release == nil {
			next.ReleaseID = res.release.ID
			return ImageProposal{Status: ImageProposed, Desired: next, DatabaseHooksChanged: hooksChanged}, nil
		}
		decl, err := s.declarationOf(ctx, res.release)
		if err != nil {
			return ImageProposal{}, err
		}
		decl.Database = database
		next.Release, next.ReleaseID = &decl, ""
		return ImageProposal{Status: ImageProposed, Desired: next}, nil
	}
	// A new declaration needs a free version, even when it carries no hooks.
	_, err = s.repos.Releases().GetByVersion(ctx, res.current.ProjectID, version)
	if err == nil {
		return await("already registered in this project")
	}
	if !errors.Is(err, port.ErrNotFound) {
		return ImageProposal{}, err
	}
	if admission == nil {
		return ImageProposal{Status: ImageAwaiting, Desired: desired}, nil
	}
	if res.current.Source.Provider != config.DeclaredSourceProvider {
		return ImageProposal{}, errors.New("image automation can declare a release only for a git source")
	}
	locator := res.repository + "@" + res.candidate.Digest.String()
	revision, verdict, err := admission.AdmitBuilt(ctx, locator, res.current.Source.Repository)
	if err != nil {
		return ImageProposal{}, fmt.Errorf("%w: %w", ErrDeclarationRefused, err)
	}
	decl := config.DeclaredRelease{
		Version:   version,
		Source:    config.DeclaredSource{Provider: config.DeclaredSourceProvider, Repository: res.current.Source.Repository, Revision: revision},
		Artifacts: []config.DeclaredArtifact{{Role: "app", Kind: config.DeclaredArtifactKind, Locator: locator}},
		Database:  database,
	}
	if err := decl.Validate(); err != nil {
		return ImageProposal{}, fmt.Errorf("%w: %w", ErrDeclarationRefused, err)
	}
	next.Release, next.ReleaseID = &decl, ""
	return ImageProposal{Status: ImageProposed, Desired: next, Verdict: verdict}, nil
}

// declarationOf renders a catalog release as a Git declaration.
func (s DeploymentService) declarationOf(ctx context.Context, rel release.Release) (config.DeclaredRelease, error) {
	decl := config.DeclaredRelease{Version: rel.Version, Source: config.DeclaredSource{
		Provider: rel.Source.Provider, Repository: rel.Source.Repository, Revision: rel.Source.Revision,
	}, Database: config.DeclareDatabase(rel.Database)}
	for _, ra := range rel.Artifacts {
		a, err := s.repos.Artifacts().Get(ctx, ra.ArtifactID)
		if err != nil {
			return config.DeclaredRelease{}, err
		}
		decl.Artifacts = append(decl.Artifacts, config.DeclaredArtifact{
			Role: ra.Role, Kind: string(a.Kind), Locator: strings.TrimPrefix(a.Locator, "oci://"),
		})
	}
	return decl, decl.Validate()
}

type imageResolution struct {
	release    release.Release
	changed    bool
	candidate  ImageCandidate
	repository string
	current    release.Release
	targetRef  string
}

func (s DeploymentService) resolveDesiredImage(ctx context.Context, envID identity.EnvironmentID, desired config.DesiredRelease,
	authorize func(config.Target) error, resolve func(repository, version string, current digest.Digest) (ImageCandidate, error)) (imageResolution, error) {
	if authorize == nil {
		return imageResolution{}, ErrPolicyRefused
	}
	env, err := s.repos.Environments().Get(ctx, envID)
	if err != nil {
		return imageResolution{}, err
	}
	current, err := s.repos.Releases().Get(ctx, desired.ReleaseID)
	if err != nil {
		return imageResolution{}, err
	}
	strategy := desired.Strategy
	if strategy == "" {
		strategy = deployment.StrategyRolling
	}
	cfg, app, err := s.releaseConfig(ctx, env, current, strategy)
	if err != nil {
		return imageResolution{}, err
	}
	if err := authorize(cfg.Spec.Target); err != nil {
		return imageResolution{}, err
	}
	if app.Kind != artifact.KindOCIImage {
		return imageResolution{}, fmt.Errorf("%w: release %s deploys a %s artifact; declare the running image as the release (\"release\" with an oci-image artifact, ADR-0010) or remove imagePolicy",
			ErrImageReleaseRequired, desired.ReleaseID, app.Kind)
	}
	repo := imageRepository(app.Locator)
	candidate, err := resolve(repo, current.Version, app.Digest)
	if err != nil || candidate.Digest.IsZero() || candidate.Digest == app.Digest {
		return imageResolution{}, err
	}
	res := imageResolution{changed: true, candidate: candidate, repository: repo, current: current, targetRef: cfg.Spec.Target.Ref}
	if current.Database.BackwardCompatible {
		return res, nil
	}
	published, err := s.repos.Artifacts().GetByDigest(ctx, env.ProjectID, artifact.KindOCIImage, candidate.Digest.String())
	if errors.Is(err, port.ErrNotFound) {
		return res, nil
	}
	if err != nil {
		return imageResolution{}, err
	}
	if imageRepository(published.Locator) != repo {
		return res, nil
	}
	releases, err := s.repos.Releases().List(ctx, env.ProjectID)
	if err != nil {
		return imageResolution{}, err
	}
	var matches []release.Release
	for _, next := range releases {
		id, _ := next.ArtifactFor("app")
		if id != published.ID || len(next.Artifacts) != 1 ||
			(candidate.Version != "" && strings.TrimPrefix(next.Version, "v") != strings.TrimPrefix(candidate.Version, "v")) {
			continue
		}
		if desired.Release != nil && (next.Source.Provider != current.Source.Provider || next.Source.Repository != current.Source.Repository) {
			continue
		}
		matches = append(matches, next)
	}
	// Two versions can hold the same image: the one that keeps the current
	// hooks goes first. Nothing is guessed between equals.
	if len(matches) > 1 {
		matches = slices.DeleteFunc(matches, func(r release.Release) bool { return r.Database != current.Database })
		if len(matches) != 1 {
			return imageResolution{}, errors.New("image automation found multiple matching releases")
		}
	}
	if len(matches) == 1 {
		res.release = matches[0]
	}
	return res, nil
}

func imageRepository(locator string) string {
	ref, _, _ := strings.Cut(strings.TrimPrefix(locator, "oci://"), "@")
	host, repo := imageupdate.ParseRef(ref)
	return host + "/" + repo
}
