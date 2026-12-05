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

func helmArchiveBinding(target config.Target, root string, chart map[string]any) (environment.TargetBinding, artifact.Artifact, []Loss) {
	binding, namespace, _, losses := referencedKubernetesBinding(target, "manifestFrom")
	if len(losses) > 0 {
		return environment.TargetBinding{}, artifact.Artifact{}, losses
	}
	const field = "spec.target.spec.manifestFrom.helm"
	fail := func(key, reason string) (environment.TargetBinding, artifact.Artifact, []Loss) {
		return environment.TargetBinding{}, artifact.Artifact{}, []Loss{{Field: field + key, Reason: reason}}
	}
	for key := range chart {
		switch key {
		case "chart", "releaseName", "namespace", "values":
		default:
			return fail("", "use a local packaged chart with no remote repository or version override")
		}
	}
	if val := chart["values"]; val != nil {
		files, ok := val.([]any)
		if !ok || len(files) > 0 {
			return fail(".values", "package the effective values into the chart before migration")
		}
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
	file, _ := chart["chart"].(string)
	path := strings.TrimPrefix(file, "./")
	content, ok := readLocalArtifact(root, path)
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
