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

// ValidateInlineDeployment checks the inline Kubernetes contract of an OCI
// image binding and returns the container's image. The release image replaces
// the image of one container, so the manifest must be one apps/v1 Deployment
// that matches the binding and runs exactly one container and no init
// containers. Every other pod-spec field is the workload's own and passes
// through. A credential-named setting must come from a Secret: the manifest is
// stored with the environment and returned by the catalog (INV-012).
func ValidateInlineDeployment(manifest, namespace, resource string) (string, error) {
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	var doc inlineDeployment
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return "", errors.New(`the binding has no inline "manifest": an OCI image release replaces the image in the reviewed Deployment the binding carries`)
	} else if err != nil {
		return "", fmt.Errorf("expected one Deployment as valid YAML: %w", decodeError(err))
	}
	var extra any
	switch err := dec.Decode(&extra); {
	case err == nil:
		return "", errors.New("expected exactly one document in the inline manifest")
	case !errors.Is(err, io.EOF):
		return "", fmt.Errorf("expected one Deployment as valid YAML: %w", decodeError(err))
	}
	pod := doc.Spec.Template.Spec
	switch {
	case doc.APIVersion != "apps/v1" || doc.Kind != "Deployment":
		return "", errors.New("expected an apps/v1 Deployment")
	case namespace == "" || doc.Metadata.Namespace != namespace:
		return "", errors.New("the Deployment's metadata.namespace must equal the binding namespace")
	case doc.Metadata.Name == "" || "deployment/"+doc.Metadata.Name != resource:
		return "", errors.New("the Deployment must be the binding resource")
	case len(pod.InitContainers) > 0 || len(pod.EphemeralContainers) > 0:
		return "", errors.New("init containers are not supported inline; use a manifest bundle")
	case len(pod.Containers) != 1:
		return "", errors.New("expected exactly one container; use a manifest bundle for sidecars")
	case pod.Containers[0].Name == "":
		return "", errors.New("expected a named container")
	}
	if err := literalCredentials(doc, pod.Containers[0]); err != nil {
		return "", err
	}
	return pod.Containers[0].Image, nil
}

// quotedValue matches the manifest value a yaml.v3 type error quotes, such as
// "cannot unmarshal !!str `value` into int".
var quotedValue = regexp.MustCompile("`[^`]*` ?")

// decodeError keeps the decoder's line numbers and YAML types and drops any
// quoted value, which may be a credential (INV-012).
func decodeError(err error) error {
	return errors.New(quotedValue.ReplaceAllString(err.Error(), ""))
}

func literalCredentials(doc inlineDeployment, container inlineContainer) error {
	for _, env := range container.Env {
		if env.ValueFrom == nil && env.Value != "" && CredentialName(env.Name) {
			return fmt.Errorf("container env %s holds a literal credential; use valueFrom.secretKeyRef", env.Name)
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
