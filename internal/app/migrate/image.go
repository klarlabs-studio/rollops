package migrate

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

var (
	namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	resourcePattern  = regexp.MustCompile(`^deployment/[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	targetRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]*$`)
	// The optional first component is a registry and port. The last component
	// can carry a tag as long as it is followed by the immutable digest.
	imageNamePattern = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9.-]*(?::[0-9]+)?/)?(?:[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*/)*[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?$`)
)

func targetBinding(t config.Target) (environment.TargetBinding, artifact.Artifact, []Loss) {
	var binding environment.TargetBinding
	var image artifact.Artifact
	if t.Kind != "kubernetes" {
		return binding, image, []Loss{{Field: "spec.target.kind", Reason: "automatic config translation is unavailable for this target driver"}}
	}

	condition, losses := healthCondition(t)
	exclusions, ignoreLosses := ignoreDifferences(t)
	losses = append(losses, ignoreLosses...)
	_, pruneLosses := kubernetesPrune(t, false)
	losses = append(losses, pruneLosses...)
	losses = append(losses, kubernetesReapLosses(t)...)
	add := func(field, reason string) { losses = append(losses, Loss{Field: field, Reason: reason}) }
	if !targetRefPattern.MatchString(t.Ref) {
		add("spec.target.ref", "supply a stable Kubernetes target identity")
	}
	switch t.Criticality {
	case "", "low", "medium", "high", "critical":
	default:
		add("spec.target.criticality", "supply a supported criticality band")
	}
	unknownOptions := false
	for _, key := range slices.Sorted(maps.Keys(t.Spec)) {
		switch key {
		case "resource", "namespace", "manifest", "image", "healthCondition", "ignoreDifferences", "prune", "reapOnDelete", "reapTypes":
		case "context", "kubeconfig":
			add("spec.target.spec."+key, "register a single matching cluster and namespace in ROLLOPS_CLUSTERS")
		case "ignore", "manifestFrom", "helm", "kustomize", "oci", "bucket":
			add("spec.target.spec."+key, "the typed compatibility planner cannot retain this target option")
		default:
			unknownOptions = true
		}
	}
	if unknownOptions {
		add("spec.target.spec", "the typed compatibility planner cannot retain additional target options")
	}

	namespace, _ := t.Spec["namespace"].(string)
	resource, _ := t.Spec["resource"].(string)
	if !namespacePattern.MatchString(namespace) || len(namespace) > 63 {
		add("spec.target.spec.namespace", "supply an explicit Kubernetes namespace")
	}
	if !resourcePattern.MatchString(resource) {
		add("spec.target.spec.resource", "supply a deployment/<name> resource")
	}
	manifest, _ := t.Spec["manifest"].(string)
	inlineImage, inlineErr := kubernetes.ValidateInlineDeployment(manifest, namespace, resource)
	ok := inlineErr == nil
	if !ok {
		add("spec.target.spec.manifest", "supply one inline single-container Deployment matching the namespace and resource: "+inlineErr.Error())
	}
	imageRef := inlineImage
	imageField := "spec.target.spec.manifest.image"
	if raw, present := t.Spec["image"]; present {
		override, isString := raw.(string)
		switch {
		case !isString:
			add("spec.target.spec.image", "supply a digest-pinned image string")
		case override != "":
			imageRef, imageField = override, "spec.target.spec.image"
		}
	}
	if ok || imageRef != "" {
		ref, pin, _ := strings.Cut(imageRef, "@")
		d, err := digest.Parse(pin)
		if !strings.Contains(ref, "/") || !imageNamePattern.MatchString(ref) || err != nil || d.Algorithm() != digest.SHA256 {
			add(imageField, "supply a repository-qualified OCI image pinned by a full sha256 digest")
		} else {
			image = artifact.Artifact{Kind: artifact.KindOCIImage, Digest: d, Locator: "oci://" + imageRef}
		}
	}
	if len(losses) > 0 {
		return binding, image, losses
	}

	manifest, ok = migrationManifest(manifest, imageRef)
	if !ok {
		return binding, image, []Loss{{Field: "spec.target.spec.manifest", Reason: "use explicit Deployment fields and keep credentials out of manifest labels"}}
	}
	cfg := map[string]value.Ref{
		"ref": value.Literal(t.Ref), "namespace": value.Literal(namespace), "resource": value.Literal(resource),
		"manifest": value.Literal(manifest),
	}
	if condition != "" {
		cfg["healthCondition"] = value.Literal(condition)
	}
	if exclusions != "" {
		cfg["ignoreDifferences"] = value.Literal(exclusions)
	}
	if t.Criticality != "" {
		cfg["criticality"] = value.Literal(t.Criticality)
	}
	return environment.TargetBinding{Driver: t.Kind, Config: cfg}, image, nil
}

// migrationManifest drops comments and replaces the unused image when an
// override was supplied. Only the image that will deploy enters the bundle.
func migrationManifest(manifest, image string) (string, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(manifest), &doc); err != nil || !cleanManifestNode(&doc) {
		return "", false
	}
	container := doc.Content[0]
	for _, field := range []string{"spec", "template", "spec", "containers"} {
		container = manifestField(container, field)
		if container == nil {
			return "", false
		}
	}
	container = container.Content[0]
	node := manifestField(container, "image")
	if node == nil || node.Tag != "!!str" {
		return "", false
	}
	*node = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: image}
	yamlBytes, err := yaml.Marshal(&doc)
	return string(yamlBytes), err == nil
}

func manifestField(node *yaml.Node, field string) *yaml.Node {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == field {
			return node.Content[i+1]
		}
	}
	return nil
}

func cleanManifestNode(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode || node.Tag == "!!merge" {
		return false
	}
	if node.Kind == yaml.MappingNode && !safeManifestLabels(node) {
		return false
	}
	node.Anchor, node.HeadComment, node.LineComment, node.FootComment = "", "", "", ""
	for _, child := range node.Content {
		if !cleanManifestNode(child) {
			return false
		}
	}
	return true
}

// The strict Deployment shape permits labels and selectors as free-form maps.
// Reject recognized credential keys rather than rewriting the desired state.
func safeManifestLabels(node *yaml.Node) bool {
	for _, key := range []string{"labels", "matchLabels"} {
		field := manifestField(node, key)
		if field == nil || field.Kind != yaml.MappingNode {
			continue
		}
		var labels map[string]string
		if err := field.Decode(&labels); err != nil || !maps.Equal(labels, identity.RedactSecrets(labels)) {
			return false
		}
	}
	return true
}
