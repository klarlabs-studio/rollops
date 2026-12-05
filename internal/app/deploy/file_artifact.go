package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/engine"
)

// ErrArtifactContent reports a staged file that could not be verified.
var ErrArtifactContent = errors.New("deploy: staged artifact is unavailable or invalid")

// MaxStagedArtifactSize bounds staged content retained for rollback in the store.
const MaxStagedArtifactSize = 16 << 20

func (s DeploymentService) loadStagedArtifact(ctx context.Context, a artifact.Artifact) (*engine.StagedArtifact, error) {
	switch a.Kind {
	case artifact.KindFile, artifact.KindManifestBundle, artifact.KindHelmChart:
	default:
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.artifactRoot == "" || !filepath.IsAbs(s.artifactRoot) {
		return nil, fmt.Errorf("%w: set ROLLOPS_ARTIFACT_ROOT to an absolute directory", ErrArtifactContent)
	}
	path, ok := strings.CutPrefix(a.Locator, "file:")
	if !ok || path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\:") {
		return nil, fmt.Errorf("%w: use file:<relative-path> in the project staging directory", ErrArtifactContent)
	}
	if a.Size > MaxStagedArtifactSize {
		return nil, fmt.Errorf("%w: file exceeds the 16 MiB limit", ErrArtifactContent)
	}
	root, err := os.OpenRoot(s.artifactRoot)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot open artifact root", ErrArtifactContent)
	}
	defer func() { _ = root.Close() }()
	project, err := root.OpenRoot(string(a.ProjectID))
	if err != nil {
		return nil, fmt.Errorf("%w: cannot open project staging directory", ErrArtifactContent)
	}
	defer func() { _ = project.Close() }()
	// Inspect before opening to reject special files such as named pipes.
	// The staging directory is managed by the operator who stages the artifacts.
	info, err := project.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: expected a regular file in the project staging directory", ErrArtifactContent)
	}
	f, err := project.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot open staged file", ErrArtifactContent)
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxStagedArtifactSize {
		return nil, fmt.Errorf("%w: expected a regular file no larger than 16 MiB", ErrArtifactContent)
	}
	content, err := io.ReadAll(io.LimitReader(f, MaxStagedArtifactSize+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read staged file", ErrArtifactContent)
	}
	if len(content) > MaxStagedArtifactSize || a.Size != 0 && int64(len(content)) != a.Size || !a.Digest.Matches(content) {
		return nil, fmt.Errorf("%w: content does not match the registered digest and size", ErrArtifactContent)
	}
	return &engine.StagedArtifact{Kind: a.Kind, Digest: a.Digest, Content: content}, nil
}
