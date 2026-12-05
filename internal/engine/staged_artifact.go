package engine

import (
	"bytes"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/security"
	pt "go.klarlabs.de/rollops/pkg/target"
)

// StagedArtifact is the payload fetched for a release, with its immutable identity.
type StagedArtifact struct {
	Kind    artifact.Kind
	Digest  digest.Digest
	Content []byte
}

func (a *StagedArtifact) isChart() bool {
	return a != nil && a.Kind == artifact.KindHelmChart
}

func (e *Engine) releaseManifest(cfg *config.Config, root string, staged *StagedArtifact) (pt.Manifest, error) {
	m, err := manifestFromConfig(cfg, root)
	if err != nil || staged == nil {
		return m, err
	}
	if policy := e.artifact; policy != nil && (policy.Mode == security.VerifyEnforce || policy.Mode == "" && policy.Verifier != nil) {
		return pt.Manifest{}, fmt.Errorf("%w: enforcing artifact provenance requires a verifier for staged artifacts", ErrUnsupported)
	}
	content := bytes.Clone(staged.Content)
	if !staged.Digest.Matches(content) {
		return pt.Manifest{}, fmt.Errorf("%w: staged content does not match the release artifact digest", ErrPlanChanged)
	}
	switch staged.Kind {
	case artifact.KindFile:
		m.FileArtifact = true
	case artifact.KindManifestBundle, artifact.KindHelmChart:
		m.ManifestArtifact = true
	default:
		return pt.Manifest{}, ErrUnsupported
	}
	m.Rendered = content
	m.Checksum = staged.Digest.String()
	return m, nil
}

func validateArtifactRollback(current, prior pt.Manifest) error {
	if !current.IsStagedArtifact() && !prior.IsStagedArtifact() {
		return nil
	}
	// A target ref alone does not establish that the binding still refers to
	// the same destination. Check the destination before applying its prior artifact.
	if current.FileArtifact != prior.FileArtifact || current.ManifestArtifact != prior.ManifestArtifact || current.Kind != prior.Kind || !bytes.Equal(current.Spec, prior.Spec) {
		return ErrDeploymentState
	}
	d, err := digest.Parse(prior.Checksum)
	if err != nil || !d.Matches(prior.Rendered) {
		return fmt.Errorf("%w: stored artifact snapshot does not match its artifact digest", ErrDeploymentState)
	}
	return nil
}
