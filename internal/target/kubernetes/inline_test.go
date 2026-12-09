package kubernetes

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

const inlineImage = "registry.example.test/shop/api:v1.0.0@sha256:1111111111111111111111111111111111111111111111111111111111111111"

func inlineFixture(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/inline-deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A Deployment adopted from production carries far more than a name and an
// image. The inline contract is about which workload and which container the
// release image lands in, so every other pod-spec field passes through.
func TestInlineDeploymentAcceptsAProductionShapedDeployment(t *testing.T) {
	image, err := ValidateInlineDeployment(inlineFixture(t), "shop", "deployment/api")
	if err != nil {
		t.Fatalf("production-shaped Deployment refused: %v", err)
	}
	if image != inlineImage {
		t.Fatalf("image = %q, want %q", image, inlineImage)
	}
}

func TestInlineDeploymentRefusesWhatTheImageOverrideCannotTarget(t *testing.T) {
	base := inlineFixture(t)
	container := "      containers:\n        - name: api\n"
	sidecar := container + "          image: registry.example.test/shop/proxy@sha256:2222222222222222222222222222222222222222222222222222222222222222\n        - name: api-main\n"
	for _, tt := range []struct {
		name, manifest, namespace, resource, reason string
	}{
		{"empty", "", "shop", "deployment/api", `the binding has no inline "manifest"`},
		{"only a comment", "# reviewed elsewhere\n", "shop", "deployment/api", `the binding has no inline "manifest"`},
		{"another kind", strings.Replace(base, "kind: Deployment", "kind: StatefulSet", 1), "shop", "statefulset/api", "apps/v1 Deployment"},
		{"another API version", strings.Replace(base, "apiVersion: apps/v1", "apiVersion: apps/v1beta2", 1), "shop", "deployment/api", "apps/v1 Deployment"},
		{"a second document", base + "---\napiVersion: v1\nkind: Service\nmetadata: {name: api}\n", "shop", "deployment/api", "exactly one document"},
		{"another namespace", base, "payments", "deployment/api", "namespace"},
		{"no namespace", strings.Replace(base, "  namespace: shop\n", "", 1), "shop", "deployment/api", "namespace"},
		{"another workload", base, "shop", "deployment/web", "resource"},
		{"two containers", strings.Replace(base, container, sidecar, 1), "shop", "deployment/api", "exactly one container"},
		{"an unnamed container", strings.Replace(base, "        - name: api\n", "        - name: \"\"\n", 1), "shop", "deployment/api", "named container"},
		{"an init container", strings.Replace(base, "      containers:\n", "      initContainers:\n        - {name: migrate, image: registry.example.test/shop/api@sha256:1111111111111111111111111111111111111111111111111111111111111111}\n      containers:\n", 1), "shop", "deployment/api", "init containers"},
		{"malformed YAML", "apiVersion: apps/v1\nkind: [", "shop", "deployment/api", "expected one Deployment as valid YAML: yaml: line 2"},
		{"a field of the wrong shape", strings.Replace(base, "  labels: {app: api}\n", "  labels: {app: [api]}\n", 1), "shop", "deployment/api", "expected one Deployment as valid YAML: yaml: unmarshal errors:\n  line 9: cannot unmarshal !!seq into string"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ValidateInlineDeployment(tt.manifest, tt.namespace, tt.resource)
			if err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("err = %v, want a refusal mentioning %q", err, tt.reason)
			}
		})
	}
}

// INV-012: a decode error names the line and the YAML types, never a value
// from the manifest, which may be a credential.
func TestInlineDeploymentDecodeErrorsQuoteNoValue(t *testing.T) {
	manifest := strings.Replace(inlineFixture(t), "      containers:\n", "      containers: s3cr3t-literal\n      unused:\n", 1)
	_, err := ValidateInlineDeployment(manifest, "shop", "deployment/api")
	if err == nil || !strings.Contains(err.Error(), "cannot unmarshal !!str into") || !strings.Contains(err.Error(), "line 33") {
		t.Fatalf("err = %v, want the decoder's line and types", err)
	}
	if strings.Contains(err.Error(), "s3cr3t-literal") {
		t.Fatalf("decode error quotes a manifest value: %v", err)
	}
}

// INV-012: the inline manifest is stored in the environment and returned by
// the catalog API. A literal credential there is a secret value in public
// state, so credential-named settings must come from a Secret reference.
func TestInlineDeploymentKeepsLiteralCredentialsOutOfTheBinding(t *testing.T) {
	base := inlineFixture(t)
	literal := func(name string) string {
		return strings.Replace(base, "            - {name: GOMEMLIMIT", "            - {name: "+name+", value: \"do-not-store\"}\n            - {name: GOMEMLIMIT", 1)
	}
	for _, name := range []string{
		"SHOP_API_KEY", "SHOP_APIKEY", "AUTHORIZATION", "SHOP_CREDENTIALS", "SHOP_DSN",
		"SHOP_PASSPHRASE", "SHOP_PASSWD", "DB_PASSWORD", "SHOP_PRIVATE_KEY", "CLIENT_SECRET",
		"GITHUB_TOKEN", "github_token",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ValidateInlineDeployment(literal(name), "shop", "deployment/api")
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "secretKeyRef") {
				t.Fatalf("literal %s accepted or unexplained: %v", name, err)
			}
			if strings.Contains(err.Error(), "do-not-store") {
				t.Fatalf("refusal echoes the value: %v", err)
			}
		})
	}
	for _, name := range []string{"SHOP_TOKEN_FILE", "SHOP_SECRETS_PATH", "SHOP_SECRET_DIR", "SHOP_SECRET_NAME", "SHOP_KEY_ID", "SHOP_REGISTRY_CREDENTIAL_HOST", "SHOP_TLS_KEY"} {
		t.Run("allows "+name, func(t *testing.T) {
			if _, err := ValidateInlineDeployment(literal(name), "shop", "deployment/api"); err != nil {
				t.Fatalf("%s names where a credential is, not the credential: %v", name, err)
			}
		})
	}

	for _, tt := range []struct{ name, from, to string }{
		{"a credential label", "  labels: {app: api}\nspec:", "  labels: {app: api, api-token: do-not-store}\nspec:"},
		{"a credential pod label", "      labels: {app: api}\n      annotations:", "      labels: {app: api, secret: do-not-store}\n      annotations:"},
		{"a credential annotation", "        prometheus.io/scrape: \"true\"\n", "        prometheus.io/scrape: \"true\"\n        example.test/password: do-not-store\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ValidateInlineDeployment(strings.Replace(base, tt.from, tt.to, 1), "shop", "deployment/api")
			if err == nil || strings.Contains(err.Error(), "do-not-store") {
				t.Fatalf("err = %v, want a refusal that does not echo the value", err)
			}
		})
	}
}

// The plan for an inline image binding hands the target the reviewed manifest
// and the release image. What reaches the cluster must be that manifest with
// only the container image replaced by the release digest.
func TestInlineApplyChangesOnlyTheImage(t *testing.T) {
	manifest := inlineFixture(t)
	release := "registry.example.test/shop/api@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	desired, err := json.Marshal(map[string]any{
		"namespace": "shop", "resource": "deployment/api", "manifest": manifest, "image": release,
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := &fakeCluster{}
	if _, err := newWith(cl).Apply(context.Background(), targetv1.ApplyRequest{
		Desired:        targetv1.DesiredState{Kind: "kubernetes", Spec: desired, Checksum: "sum-inline"},
		IdempotencyKey: key("inline"),
	}); err != nil || len(cl.applied) != 1 {
		t.Fatalf("apply: %v, applied %d", err, len(cl.applied))
	}

	var reviewed, applied map[string]any
	if err := yaml.Unmarshal([]byte(manifest), &reviewed); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(cl.applied[0], &applied); err != nil {
		t.Fatal(err)
	}
	pod := func(doc map[string]any) map[string]any {
		return doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	}
	container := pod(applied)["containers"].([]any)[0].(map[string]any)
	if container["image"] != release {
		t.Fatalf("applied image = %v, want the release digest %s", container["image"], release)
	}
	for _, field := range []string{"env", "startupProbe", "livenessProbe", "readinessProbe", "securityContext", "resources", "volumeMounts", "ports"} {
		if container[field] == nil {
			t.Errorf("container %s dropped", field)
		}
	}
	for _, field := range []string{"volumes", "securityContext", "imagePullSecrets", "affinity"} {
		if pod(applied)[field] == nil {
			t.Errorf("pod %s dropped", field)
		}
	}

	pod(reviewed)["containers"].([]any)[0].(map[string]any)["image"] = release
	if !reflect.DeepEqual(reviewed, applied) {
		t.Fatalf("applied manifest differs from the reviewed one beyond the image:\nreviewed %v\napplied  %v", reviewed, applied)
	}
}
