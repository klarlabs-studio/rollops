package engine

import (
	"bytes"
	"fmt"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/security"
	pt "go.klarlabs.de/rollops/pkg/target"
)

// FileArtifact is the payload fetched for a release, with its immutable digest.
type FileArtifact struct {
	Digest  digest.Digest
	Content []byte
}

func (e *Engine) releaseManifest(cfg *config.Config, root string, file *FileArtifact) (pt.Manifest, error) {
	m, err := manifestFromConfig(cfg, root)
	if err != nil || file == nil {
		return m, err
	}
	if policy := e.artifact; policy != nil && (policy.Mode == security.VerifyEnforce || policy.Mode == "" && policy.Verifier != nil) {
		return pt.Manifest{}, fmt.Errorf("%w: enforcing artifact provenance requires a verifier for file artifacts", ErrUnsupported)
	}
	content := bytes.Clone(file.Content)
	if !file.Digest.Matches(content) {
		return pt.Manifest{}, fmt.Errorf("%w: file content does not match the release artifact digest", ErrPlanChanged)
	}
	m.FileArtifact = true
	m.Rendered = content
	m.Checksum = file.Digest.String()
	return m, nil
}

func validateFileRollback(current, prior pt.Manifest) error {
	if !current.FileArtifact && !prior.FileArtifact {
		return nil
	}
	// A target ref alone does not establish that the binding still refers to
	// the same destination. Rollback must not apply a file to a former binding.
	if !current.FileArtifact || !prior.FileArtifact || current.Kind != prior.Kind || !bytes.Equal(current.Spec, prior.Spec) {
		return ErrDeploymentState
	}
	d, err := digest.Parse(prior.Checksum)
	if err != nil || !d.Matches(prior.Rendered) {
		return fmt.Errorf("%w: stored file snapshot does not match its artifact digest", ErrDeploymentState)
	}
	return nil
}
