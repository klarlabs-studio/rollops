package migrate

import (
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

// UsesManifestSnapshot reports whether a rendered manifest can replace the source.
func UsesManifestSnapshot(target config.Target) bool {
	return kustomizeSource(target) != "" || remoteBundleSource(target) != "" || inlineManifest(target) != ""
}

func inlineManifest(target config.Target) string {
	if target.Kind != "kubernetes" {
		return ""
	}
	manifest, _ := target.Spec["manifest"].(string)
	return manifest
}

func inlineManifestBinding(target config.Target, opts Options, manifest string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	const field = "spec.target.spec.manifest"
	if _, hasOverride := target.Spec["image"]; hasOverride {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{
			{Field: "spec.target.spec.image", Reason: "pin the effective images in the inline manifest before extracting the bundle"},
		}
	}
	binding, bundle, losses := manifestArtifactBinding(target, opts.ConfigRoot, opts.ManifestArtifactPath, "manifest", field)
	if len(losses) == 0 && bundle.Digest != digest.Of([]byte(manifest)) {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{
			{Field: field, Reason: "copy the exact inline manifest bytes to the supplied file"},
		}
	}
	return binding, bundle, losses
}

func remoteBundleSource(target config.Target) string {
	if target.Kind != "kubernetes" || target.Spec["manifestFrom"] != nil {
		return ""
	}
	for _, key := range []string{"oci", "bucket"} {
		if _, present := target.Spec[key]; present {
			return key
		}
	}
	return ""
}

func remoteBundleBinding(target config.Target, opts Options, key string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	field := "spec.target.spec." + key
	locator := "ref"
	if key == "bucket" {
		locator = "url"
	}
	source, _ := target.Spec[key].(map[string]any)
	reference, _ := source[locator].(string)
	if strings.TrimSpace(reference) == "" {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{
			{Field: field + "." + locator, Reason: "identify the source of the supplied manifest snapshot"},
		}
	}
	for name := range source {
		switch name {
		case locator, "path", "render", "file":
		default:
			return environment.TargetBinding{}, artifact.Artifact{}, []Loss{
				{Field: field, Reason: "review the unsupported source options before producing the manifest artifact"},
			}
		}
	}
	return manifestSnapshotBinding(target, opts, key, field)
}

func kustomizeSource(target config.Target) string {
	if target.Kind != "kubernetes" {
		return ""
	}
	referenced, _ := target.Spec["manifestFrom"].(map[string]any)
	if overlay, _ := referenced["kustomize"].(string); len(referenced) == 1 && strings.TrimSpace(overlay) != "" {
		return "manifestFrom"
	}
	flat, _ := target.Spec["kustomize"].(map[string]any)
	if path, _ := flat["path"].(string); len(flat) == 1 && strings.TrimSpace(path) != "" {
		return "kustomize"
	}
	return ""
}

func kustomizeBinding(target config.Target, opts Options, sourceKey string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	field := "spec.target.spec." + sourceKey
	if sourceKey == "manifestFrom" {
		field += ".kustomize"
	}
	return manifestSnapshotBinding(target, opts, sourceKey, field)
}

func manifestSnapshotBinding(target config.Target, opts Options, sourceKey, field string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	if opts.ManifestArtifactPath == "" {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{
			{Field: field, Reason: "render the selected source and supply the reviewed manifest with --manifest-artifact"},
		}
	}
	return manifestArtifactBinding(target, opts.ConfigRoot, opts.ManifestArtifactPath, sourceKey, field)
}

func manifestBinding(target config.Target, root string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	source, _ := target.Spec["manifestFrom"].(map[string]any)
	path, _ := source["path"].(string)
	if len(source) != 1 || path == "" {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{
			{Field: "spec.target.spec.manifestFrom", Reason: "register and review a manifest bundle for sources other than a local manifest file"},
		}
	}
	return manifestArtifactBinding(target, root, path, "manifestFrom", "spec.target.spec.manifestFrom.path")
}

func manifestArtifactBinding(target config.Target, root, path, sourceKey, field string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	binding, namespace, resource, losses := referencedKubernetesBinding(target, sourceKey)
	if len(losses) > 0 {
		return environment.TargetBinding{}, artifact.Artifact{}, losses
	}
	path = strings.TrimPrefix(path, "./")
	content, ok := readLocalArtifact(root, path)
	if !ok {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{
			{Field: field, Reason: "use a regular manifest file at a relative path inside the configuration directory"},
		}
	}
	if err := kubernetes.ValidateReleaseManifest(content, namespace, resource); err != nil {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{{Field: field, Reason: err.Error()}}
	}
	return binding, artifact.Artifact{
		Kind: artifact.KindManifestBundle, Digest: digest.Of(content), Locator: "file:" + path, Size: int64(len(content)),
	}, nil
}

func referencedKubernetesBinding(target config.Target, sourceKey string) (environment.TargetBinding, string, string, []Loss) {
	condition, losses := healthCondition(target)
	exclusions, ignoreLosses := ignoreDifferences(target)
	losses = append(losses, ignoreLosses...)
	prune, pruneLosses := kubernetesPrune(target, true)
	losses = append(losses, pruneLosses...)
	losses = append(losses, kubernetesReapLosses(target)...)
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
	var extra bool
	for _, key := range slices.Sorted(maps.Keys(target.Spec)) {
		switch key {
		case "namespace", "resource", sourceKey, "healthCondition", "ignoreDifferences", "prune", "reapOnDelete", "reapTypes":
		case "context", "kubeconfig":
			add("spec.target.spec."+key, "register a single matching cluster and namespace in ROLLOPS_CLUSTERS")
		default:
			extra = true
		}
	}
	if extra {
		add("spec.target.spec", "the v1 Kubernetes binding cannot retain additional target options")
	}
	binding := environment.TargetBinding{Driver: target.Kind, Config: map[string]value.Ref{
		"ref": value.Literal(target.Ref), "namespace": value.Literal(namespace), "resource": value.Literal(resource),
	}}
	if condition != "" {
		binding.Config["healthCondition"] = value.Literal(condition)
	}
	if exclusions != "" {
		binding.Config["ignoreDifferences"] = value.Literal(exclusions)
	}
	if prune {
		binding.Config["prune"] = value.Literal("true")
	}
	if target.Criticality != "" {
		binding.Config["criticality"] = value.Literal(target.Criticality)
	}
	return binding, namespace, resource, losses
}

func readLocalArtifact(dir, path string) ([]byte, bool) {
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
