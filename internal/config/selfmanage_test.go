package config_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The self-managed manifest must hold the Deployment and nothing else.
//
// The daemon applies it with its own ServiceAccount, which cannot get
// cert-manager ClusterIssuers and must never be able to rewrite the ClusterRole
// that grants it everything else. When this manifest was the full install file,
// the API server refused the server-side dry run and the preflight applied
// nothing, three reconciles running:
//
//	clusterissuers.cert-manager.io "rollopsd-selfsigned" is forbidden: User
//	"system:serviceaccount:rollops-system:rollopsd" cannot get resource
//	"clusterissuers" in API group "cert-manager.io" at the cluster scope
//
// Bootstrap objects belong in rollopsd-infra.yaml, applied by a human once.
func TestSelfManagedManifestIsTheDeploymentAlone(t *testing.T) {
	data, err := os.ReadFile("../../deploy/kubernetes/rollopsd-deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}

	var kinds []string
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name      string `yaml:"name"`
				Namespace string `yaml:"namespace"`
			} `yaml:"metadata"`
		}
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("manifest does not parse: %v", err)
		}
		if doc.Kind == "" {
			continue // an empty document between separators
		}
		kinds = append(kinds, doc.Kind)
		if doc.Kind == "Deployment" && (doc.Metadata.Name != "rollopsd" || doc.Metadata.Namespace != "rollops-system") {
			t.Errorf("Deployment is %s/%s, want rollops-system/rollopsd",
				doc.Metadata.Namespace, doc.Metadata.Name)
		}
	}
	if len(kinds) != 1 || kinds[0] != "Deployment" {
		t.Errorf("self-managed manifest holds %v; want exactly [Deployment] — "+
			"the daemon has no permission to apply its own RBAC or TLS material", kinds)
	}
}

// Bootstrap is the other half: whatever the daemon may not apply must still be
// somewhere a human can apply, or a fresh install has no namespace to land in.
func TestBootstrapManifestHoldsWhatTheDaemonCannotApply(t *testing.T) {
	data, err := os.ReadFile("../../deploy/kubernetes/rollopsd-infra.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{
		"Namespace", "ClusterIssuer", "Issuer", "Certificate",
		"ServiceAccount", "ClusterRole", "ClusterRoleBinding",
		"PersistentVolumeClaim", "Service",
	} {
		if !strings.Contains(string(data), "kind: "+kind+"\n") {
			t.Errorf("rollopsd-infra.yaml has no %s; a clean install would not come up", kind)
		}
	}
	if strings.Contains(string(data), "kind: Deployment\n") {
		t.Error("rollopsd-infra.yaml also defines the Deployment; applying bootstrap would " +
			"clobber whatever the daemon rolled out")
	}
}
