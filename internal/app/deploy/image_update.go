package deploy

import (
	"context"
	"errors"
	"strings"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/imageupdate"
)

// ImageCandidate is a registry observation that can be matched against the catalog.
type ImageCandidate struct {
	Digest  digest.Digest
	Version string // set for semantic version selection
}

// ResolveDesiredImageRelease matches a registry observation to an existing
// immutable release for the same project and OCI repository. It distinguishes
// a registry change that lacks a release from one that can advance Git.
func (s DeploymentService) ResolveDesiredImageRelease(ctx context.Context, envID identity.EnvironmentID, desired config.DesiredRelease,
	authorize func(config.Target) error, resolve func(repository, version string, current digest.Digest) (ImageCandidate, error)) (identity.ReleaseID, bool, error) {
	if authorize == nil {
		return "", false, ErrPolicyRefused
	}
	env, err := s.repos.Environments().Get(ctx, envID)
	if err != nil {
		return "", false, err
	}
	current, err := s.repos.Releases().Get(ctx, desired.ReleaseID)
	if err != nil {
		return "", false, err
	}
	strategy := desired.Strategy
	if strategy == "" {
		strategy = deployment.StrategyRolling
	}
	cfg, app, err := s.releaseConfig(ctx, env, current, strategy)
	if err != nil {
		return "", false, err
	}
	if err := authorize(cfg.Spec.Target); err != nil {
		return "", false, err
	}
	if app.Kind != artifact.KindOCIImage {
		return "", false, errors.New("image automation requires an OCI image release")
	}
	repo := imageRepository(app.Locator)
	candidate, err := resolve(repo, current.Version, app.Digest)
	if err != nil || candidate.Digest.IsZero() || candidate.Digest == app.Digest {
		return "", false, err
	}
	published, err := s.repos.Artifacts().GetByDigest(ctx, env.ProjectID, artifact.KindOCIImage, candidate.Digest.String())
	if errors.Is(err, port.ErrNotFound) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	if imageRepository(published.Locator) != repo {
		return "", true, nil
	}
	releases, err := s.repos.Releases().List(ctx, env.ProjectID)
	if err != nil {
		return "", false, err
	}
	var selected identity.ReleaseID
	for _, next := range releases {
		id, _ := next.ArtifactFor("app")
		if id != published.ID || len(next.Artifacts) != 1 ||
			(candidate.Version != "" && strings.TrimPrefix(next.Version, "v") != strings.TrimPrefix(candidate.Version, "v")) {
			continue
		}
		if selected != "" {
			return "", false, errors.New("image automation found multiple matching releases")
		}
		selected = next.ID
	}
	return selected, true, nil
}

func imageRepository(locator string) string {
	ref, _, _ := strings.Cut(strings.TrimPrefix(locator, "oci://"), "@")
	host, repo := imageupdate.ParseRef(ref)
	return host + "/" + repo
}
