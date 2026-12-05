package engine

import (
	"bytes"
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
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

func (e *Engine) releaseManifest(cfg *config.Config, root string, staged *StagedArtifact) (rollout.Manifest, error) {
	m, err := manifestFromConfig(cfg, root)
	if err != nil || staged == nil {
		return m, err
	}
	if policy := e.artifact; policy != nil && (policy.Mode == security.VerifyEnforce || policy.Mode == "" && policy.Verifier != nil) {
		return rollout.Manifest{}, fmt.Errorf("%w: enforcing artifact provenance requires a verifier for staged artifacts", ErrUnsupported)
	}
	// Leave room for the rest of the request under the Target v1 gRPC receive limit.
	if m.Kind == "plugin" && len(staged.Content) > 3<<20 {
		return rollout.Manifest{}, fmt.Errorf("%w: plugin release file exceeds 3 MiB", ErrUnsupported)
	}
	content := bytes.Clone(staged.Content)
	if !staged.Digest.Matches(content) {
		return rollout.Manifest{}, fmt.Errorf("%w: staged content does not match the release artifact digest", ErrPlanChanged)
	}
	switch staged.Kind {
	case artifact.KindFile:
		m.FileArtifact = true
	case artifact.KindManifestBundle, artifact.KindHelmChart:
		m.ManifestArtifact = true
	default:
		return rollout.Manifest{}, ErrUnsupported
	}
	m.Rendered = content
	m.Checksum = staged.Digest.String()
	return m, nil
}

func validateArtifactRollback(current, prior rollout.Manifest) error {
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

// preflightPluginArtifact asks an installed plugin to admit the reviewed bytes.
// Provider diagnostics can contain content and stay out of public plan errors.
func preflightPluginArtifact(ctx context.Context, tgt *targetv1.Bound, m rollout.Manifest, rejection error) error {
	if m.Kind != "plugin" || !m.FileArtifact {
		return nil
	}
	if !tgt.Can(targetv1.CapabilityFileArtifact) {
		return ErrUnsupported
	}
	planned, err := tgt.Plan(ctx, targetv1.PlanRequest{Desired: desiredOf(m), Mode: targetv1.PlanPreflight})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || len(planned.Blockers) != 0 {
		return fmt.Errorf("%w: plugin could not admit the release file", rejection)
	}
	return nil
}
