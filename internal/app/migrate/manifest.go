package migrate

import (
	"io"
	"io/fs"
	"os"
	"strings"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

func manifestBinding(target config.Target, root string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	var losses []Loss
	add := func(field, reason string) { losses = append(losses, Loss{Field: field, Reason: reason}) }
	if !targetRefPattern.MatchString(target.Ref) {
		add("spec.target.ref", "supply a stable Kubernetes target identity")
	}
	switch target.Criticality {
	case "", "low", "medium", "high", "critical":
	default:
		add("spec.target.criticality", "supply a supported criticality band")
	}
	namespace, _ := target.Spec["namespace"].(string)
	resource, _ := target.Spec["resource"].(string)
	if !deploy.ValidManifestTarget(namespace, resource) {
		add("spec.target.spec", "supply an explicit namespace and a named Kubernetes workload")
	}
	for key := range target.Spec {
		if key != "namespace" && key != "resource" && key != "manifestFrom" {
			add("spec.target.spec", "the v1 manifest binding cannot retain additional target options")
			break
		}
	}
	source, _ := target.Spec["manifestFrom"].(map[string]any)
	path, _ := source["path"].(string)
	if len(source) != 1 || path == "" {
		add("spec.target.spec.manifestFrom", "register and review a manifest bundle for sources other than a local manifest file")
	}
	if len(losses) > 0 {
		return environment.TargetBinding{}, artifact.Artifact{}, losses
	}
	content, ok := readManifest(root, path)
	if !ok {
		add("spec.target.spec.manifestFrom.path", "use a regular manifest file at a relative path inside the configuration directory")
		return environment.TargetBinding{}, artifact.Artifact{}, losses
	}
	if err := kubernetes.ValidateReleaseManifest(content, namespace, resource); err != nil {
		add("spec.target.spec.manifestFrom.path", err.Error())
		return environment.TargetBinding{}, artifact.Artifact{}, losses
	}
	binding := environment.TargetBinding{Driver: target.Kind, Config: map[string]value.Ref{
		"ref": value.Literal(target.Ref), "namespace": value.Literal(namespace), "resource": value.Literal(resource),
	}}
	if target.Criticality != "" {
		binding.Config["criticality"] = value.Literal(target.Criticality)
	}
	return binding, artifact.Artifact{
		Kind: artifact.KindManifestBundle, Digest: digest.Of(content), Locator: "file:" + path, Size: int64(len(content)),
	}, nil
}

func readManifest(dir, path string) ([]byte, bool) {
	if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\:\x00") {
		return nil, false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > deploy.MaxStagedArtifactSize {
		return nil, false
	}
	file, err := root.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > deploy.MaxStagedArtifactSize {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, deploy.MaxStagedArtifactSize+1))
	return data, err == nil && len(data) <= deploy.MaxStagedArtifactSize
}
