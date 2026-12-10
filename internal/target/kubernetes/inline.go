package kubernetes

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// credentialFragments mark an environment variable, label or annotation that
// holds a credential. A name matches when, lower-cased, it contains one of
// them. The list extends the identity package's secret claims with dsn and
// passphrase, which connection strings and key files use.
var credentialFragments = []string{
	"apikey", "api_key", "authorization", "credential", "dsn", "passphrase",
	"passwd", "password", "private_key", "secret", "token",
}

// credentialPointers are name suffixes that say where a credential is, or
// which one, rather than holding it: SHOP_TOKEN_FILE, REGISTRY_CREDENTIAL_HOST.
var credentialPointers = []string{"_dir", "_file", "_host", "_id", "_name", "_path"}

// CredentialName reports whether a setting with this name holds a credential,
// so its value must come from a Secret rather than a literal in a manifest.
func CredentialName(name string) bool {
	n := strings.ToLower(name)
	for _, suffix := range credentialPointers {
		if strings.HasSuffix(n, suffix) {
			return false
		}
	}
	for _, fragment := range credentialFragments {
		if strings.Contains(n, fragment) {
			return true
		}
	}
	return false
}

type inlineMetadata struct {
	Name, Namespace string
	Labels          map[string]string
	Annotations     map[string]string
}

type inlineContainer struct {
	Name, Image string
	Env         []struct {
		Name      string
		Value     string
		ValueFrom any `yaml:"valueFrom"`
	}
}

type inlineDeployment struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string
	Metadata   inlineMetadata
	Spec       struct {
		Template struct {
			Metadata inlineMetadata
			Spec     struct {
				Containers          []inlineContainer
				InitContainers      []inlineContainer `yaml:"initContainers"`
				EphemeralContainers []inlineContainer `yaml:"ephemeralContainers"`
			}
		}
	}
}

// ValidateInlineDeployment checks the single-container inline contract: the
// manifest is one apps/v1 Deployment matching the binding that runs exactly one
// container and no init containers. It returns that container's image.
func ValidateInlineDeployment(manifest, namespace, resource string) (string, error) {
	return ValidateInlineWorkload(manifest, namespace, resource, "")
}

// ValidateInlineWorkload checks the inline Kubernetes contract of an OCI image
// binding and returns the image of the container the release replaces.
//
// Without a container name the Deployment must run exactly one container and
// no init containers. With one (ADR-0012), the named container must appear
// once among the containers. The release image also replaces every container
// and init container on the named container's repository, such as a migrate
// init container; every other image passes through and must be pinned by
// digest (INV-003).
// Every other pod-spec field is the workload's own and passes through. A
// credential-named setting must come from a Secret: the manifest is stored with
// the environment and returned by the catalog (INV-012).
func ValidateInlineWorkload(manifest, namespace, resource, container string) (string, error) {
	doc, err := decodeInlineDeployment(manifest)
	if err != nil {
		return "", err
	}
	pod := doc.Spec.Template.Spec
	switch {
	case doc.APIVersion != "apps/v1" || doc.Kind != "Deployment":
		return "", errors.New("expected an apps/v1 Deployment")
	case namespace == "" || doc.Metadata.Namespace != namespace:
		return "", errors.New("the Deployment's metadata.namespace must equal the binding namespace")
	case doc.Metadata.Name == "" || "deployment/"+doc.Metadata.Name != resource:
		return "", errors.New("the Deployment must be the binding resource")
	case len(pod.EphemeralContainers) > 0:
		return "", errors.New("ephemeral containers are not supported inline")
	}
	target, err := imageContainer(pod.Containers, pod.InitContainers, container)
	if err != nil {
		return "", err
	}
	if err := literalCredentials(doc, slices.Concat(pod.InitContainers, pod.Containers)); err != nil {
		return "", err
	}
	return target.Image, nil
}

func decodeInlineDeployment(manifest string) (inlineDeployment, error) {
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	var doc inlineDeployment
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return doc, errors.New(`the binding has no inline "manifest": an OCI image release replaces the image in the reviewed Deployment the binding carries`)
	} else if err != nil {
		return doc, fmt.Errorf("expected one Deployment as valid YAML: %w", decodeError(err))
	}
	var extra any
	switch err := dec.Decode(&extra); {
	case err == nil:
		return doc, errors.New("expected exactly one document in the inline manifest")
	case !errors.Is(err, io.EOF):
		return doc, fmt.Errorf("expected one Deployment as valid YAML: %w", decodeError(err))
	}
	return doc, nil
}

// imageContainer returns the container the release image replaces.
func imageContainer(containers, initContainers []inlineContainer, name string) (inlineContainer, error) {
	if name == "" {
		switch {
		case len(initContainers) > 0:
			return inlineContainer{}, errors.New("init containers are not supported inline; name the release container or use a manifest bundle")
		case len(containers) != 1:
			return inlineContainer{}, errors.New("expected exactly one container; name the release container or use a manifest bundle for sidecars")
		case containers[0].Name == "":
			return inlineContainer{}, errors.New("expected a named container")
		}
		return containers[0], nil
	}
	var target []inlineContainer
	for _, c := range containers {
		if c.Name == "" {
			return inlineContainer{}, errors.New("expected every container to be named")
		}
		if c.Name == name {
			target = append(target, c)
		}
	}
	switch len(target) {
	case 0:
		return inlineContainer{}, fmt.Errorf("container %q is not in the Deployment's containers", name)
	case 1:
	default:
		return inlineContainer{}, fmt.Errorf("container %q appears more than once", name)
	}
	// A container on the named container's repository takes the release image
	// too, so its own tag is never deployed. Every other image is deployed as
	// written and must be pinned (INV-003).
	repo := imageRepo(target[0].Image)
	for _, c := range containers {
		if c.Name != name && imageRepo(c.Image) != repo && !digestPinned(c.Image) {
			return inlineContainer{}, fmt.Errorf("container %s: pin its image by digest; only images on %s take the release image", c.Name, repo)
		}
	}
	for _, c := range initContainers {
		if imageRepo(c.Image) != repo && !digestPinned(c.Image) {
			return inlineContainer{}, fmt.Errorf("init container %s: pin its image by digest; only images on %s take the release image", c.Name, repo)
		}
	}
	return target[0], nil
}

var pinnedImage = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

func digestPinned(image string) bool { return pinnedImage.MatchString(image) }

// quotedValue matches the manifest value a yaml.v3 type error quotes, such as
// "cannot unmarshal !!str `value` into int".
var quotedValue = regexp.MustCompile("`[^`]*` ?")

// decodeError keeps the decoder's line numbers and YAML types and drops any
// quoted value, which may be a credential (INV-012).
func decodeError(err error) error {
	return errors.New(quotedValue.ReplaceAllString(err.Error(), ""))
}

func literalCredentials(doc inlineDeployment, containers []inlineContainer) error {
	for _, container := range containers {
		for _, env := range container.Env {
			if env.ValueFrom == nil && env.Value != "" && CredentialName(env.Name) {
				return fmt.Errorf("container env %s holds a literal credential; use valueFrom.secretKeyRef", env.Name)
			}
		}
	}
	for _, meta := range []inlineMetadata{doc.Metadata, doc.Spec.Template.Metadata} {
		for _, field := range []struct {
			what string
			m    map[string]string
		}{{"label", meta.Labels}, {"annotation", meta.Annotations}} {
			keys := slices.Sorted(maps.Keys(field.m))
			if i := slices.IndexFunc(keys, CredentialName); i >= 0 {
				return fmt.Errorf("%s %s names a credential; keep credentials out of the manifest", field.what, keys[i])
			}
		}
	}
	return nil
}
