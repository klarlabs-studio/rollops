package migrate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"strings"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/value"
)

// UsesHelm reports whether the existing target names a Helm source.
func UsesHelm(target config.Target) bool {
	_, key := helmSource(target)
	return key != ""
}

func helmSource(target config.Target) (map[string]any, string) {
	if target.Kind != "kubernetes" {
		return nil, ""
	}
	if referenced, _ := target.Spec["manifestFrom"].(map[string]any); len(referenced) == 1 {
		if chart, ok := referenced["helm"].(map[string]any); ok {
			return chart, "manifestFrom"
		}
	}
	if chart, ok := target.Spec["helm"].(map[string]any); ok {
		return chart, "helm"
	}
	return nil, ""
}

func helmArchiveBinding(target config.Target, opts Options, chart map[string]any, sourceKey string) (environment.TargetBinding, artifact.Artifact, []Loss) {
	binding, namespace, _, losses := referencedKubernetesBinding(target, sourceKey)
	if len(losses) > 0 {
		return environment.TargetBinding{}, artifact.Artifact{}, losses
	}
	field := "spec.target.spec.helm"
	if sourceKey == "manifestFrom" {
		field = "spec.target.spec.manifestFrom.helm"
	}
	fail := func(key, reason string) (environment.TargetBinding, artifact.Artifact, []Loss) {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{{Field: field + key, Reason: reason}}
	}
	for key := range chart {
		switch key {
		case "chart", "releaseName", "namespace", "values", "repo", "version":
		default:
			return fail("", "review unsupported Helm source options before producing the deployment artifact")
		}
	}
	source, _ := chart["chart"].(string)
	if strings.TrimSpace(source) == "" {
		return fail(".chart", "supply the Helm chart that produced the release")
	}
	file := opts.HelmArtifactPath
	if file == "" {
		if sourceKey != "manifestFrom" || chart["repo"] != nil || chart["version"] != nil {
			return fail(".chart", "supply a reviewed local chart package with --helm-artifact")
		}
		if val := chart["values"]; val != nil {
			files, ok := val.([]any)
			if !ok || len(files) > 0 {
				return fail(".values", "package the effective values and supply the reviewed archive with --helm-artifact")
			}
		}
		file = source
	}
	if chart["namespace"] != namespace {
		return fail(".namespace", "set the Helm template namespace to the target namespace")
	}
	releaseName := "rollops"
	if name, ok := chart["releaseName"]; ok {
		v, ok := name.(string)
		if !ok {
			return fail(".releaseName", "supply a valid Helm release name")
		}
		if v != "" {
			releaseName = v
		}
	}
	if !deploy.ValidHelmReleaseName(releaseName) {
		return fail(".releaseName", "supply a valid Helm release name")
	}
	path := strings.TrimPrefix(file, "./")
	content, ok := readLocalArtifact(opts.ConfigRoot, path)
	if !ok || !strings.HasSuffix(path, ".tgz") || !chartArchive(content) {
		return fail(".chart", "use a packaged Helm chart at a relative path inside the configuration directory")
	}

	binding.Config["releaseName"] = value.Literal(releaseName)
	return binding, artifact.Artifact{
		Kind: artifact.KindHelmChart, Digest: digest.Of(content), Locator: "file:" + path, Size: int64(len(content)),
	}, nil
}

// chartArchive checks the archive format. The typed planner renders and
// validates the workload and image digests before it creates a reviewed plan.
func chartArchive(content []byte) bool {
	reader, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		return false
	}
	defer func() { _ = reader.Close() }()
	_, err = tar.NewReader(reader).Next()
	return err == nil
}
