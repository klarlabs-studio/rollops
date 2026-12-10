package kubernetes

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

const releaseImage = "registry.example.test/shop/api@sha256:3333333333333333333333333333333333333333333333333333333333333333"

func workloadFile(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/workload-file.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func selectedWorkload(t *testing.T) string {
	t.Helper()
	manifest, err := SelectDeployment(workloadFile(t), "shop", "deployment/api")
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	return manifest
}

// ADR-0012 §1: from a reviewed file, the Deployment the binding names is the
// workload. Other documents are not taken, and review comments are not stored.
func TestSelectDeploymentTakesTheBindingsDeploymentFromAFile(t *testing.T) {
	manifest := selectedWorkload(t)
	if strings.Contains(manifest, "#") || strings.Contains(manifest, "PodDisruptionBudget") || strings.Contains(manifest, "kind: Service") {
		t.Fatalf("selected workload carries comments or other documents:\n%s", manifest)
	}
	if _, err := ValidateInlineWorkload(manifest, "shop", "deployment/api", "api"); err != nil {
		t.Fatalf("selected workload refused: %v", err)
	}
	again, err := SelectDeployment([]byte(manifest), "shop", "deployment/api")
	if err != nil || again != manifest {
		t.Fatalf("selection is not stable: %v\nfirst  %q\nsecond %q", err, manifest, again)
	}
}

func TestSelectDeploymentRefusesAnAmbiguousOrMissingWorkload(t *testing.T) {
	file := string(workloadFile(t))
	deployment := file[strings.Index(file, "apiVersion: apps/v1"):strings.Index(file, "---\napiVersion: v1\nkind: Service")]
	for _, tt := range []struct {
		name, file, namespace, resource, reason string
	}{
		{"another workload", file, "shop", "deployment/web", "no apps/v1 Deployment"},
		{"another namespace", file, "payments", "deployment/api", "no apps/v1 Deployment"},
		{"the same Deployment twice", file + "---\n" + deployment, "shop", "deployment/api", "more than one"},
		{"an alias", strings.Replace(file, "  labels: {app: api}\nspec:\n  replicas: 2", "  labels: &l {app: api}\nspec:\n  replicas: 2\n  x: *l", 1), "shop", "deployment/api", "aliases"},
		{"malformed YAML", "kind: [", "shop", "deployment/api", "valid YAML"},
		{"empty", "", "shop", "deployment/api", "no apps/v1 Deployment"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := SelectDeployment([]byte(tt.file), tt.namespace, tt.resource)
			if err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("err = %v, want a refusal mentioning %q", err, tt.reason)
			}
		})
	}
}

// ADR-0012 §4: a named container takes the release image; init containers and
// sidecars on other repositories pass through, pinned by digest (INV-003).
func TestNamedContainerPassesInitContainersAndSidecars(t *testing.T) {
	image, err := ValidateInlineWorkload(selectedWorkload(t), "shop", "deployment/api", "api")
	if err != nil {
		t.Fatalf("workload with an init container and a sidecar refused: %v", err)
	}
	if image != "registry.example.test/shop/api:v1.0.0" {
		t.Fatalf("image = %q, want the named container's", image)
	}
}

func TestNamedContainerRefusesWhatItCannotPinOrFind(t *testing.T) {
	base := selectedWorkload(t)
	pinned := func(image string) string { return image + "@sha256:" + strings.Repeat("4", 64) }
	for _, tt := range []struct {
		name, manifest, container, reason string
	}{
		{"no named container (the single-container rule)", base, "", "init containers are not supported inline"},
		{"a container that is not there", base, "worker", `container "worker" is not in the Deployment`},
		{"an init container named as the target", base, "wait-for-db", `container "wait-for-db" is not in the Deployment`},
		{"a duplicated name", strings.Replace(base, "name: contact", "name: api", 1), "api", `container "api" appears more than once`},
		{"an unpinned sidecar", strings.Replace(base, "contact:v3@sha256:"+strings.Repeat("5", 64), "contact:latest", 1), "api", "container contact: pin its image by digest"},
		{"an unpinned init container", strings.Replace(base, pinned("registry.example.test/library/busybox:1.36"), "registry.example.test/library/busybox:1.36", 1), "api", "init container wait-for-db: pin its image by digest"},
		{"an ephemeral container", strings.Replace(base, "      containers:\n", "      ephemeralContainers:\n        - {name: debug, image: x}\n      containers:\n", 1), "api", "ephemeral containers"},
		{"a literal credential in a sidecar", strings.Replace(base, "{name: CONTACT_PORT, value: \"9090\"}", "{name: CONTACT_TOKEN, value: \"t\"}", 1), "api", "CONTACT_TOKEN holds a literal credential"},
		{"a literal credential in an init container", strings.Replace(base, `command: ["sh", "-c", "until nc -z db 5432; do sleep 1; done"]`, "env: [{name: DB_PASSWORD, value: p}]", 1), "api", "DB_PASSWORD holds a literal credential"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ValidateInlineWorkload(tt.manifest, "shop", "deployment/api", tt.container)
			if err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("err = %v, want a refusal mentioning %q", err, tt.reason)
			}
		})
	}
}

// applyNamed applies a workload with a named release container through the
// target and returns the reviewed and the applied manifest, decoded.
func applyNamed(t *testing.T, manifest, sum string) (reviewed, applied map[string]any) {
	t.Helper()
	desired, err := json.Marshal(map[string]any{
		"namespace": "shop", "resource": "deployment/api", "manifest": manifest, "image": releaseImage, "container": "api",
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := &fakeCluster{}
	if _, err := newWith(cl).Apply(context.Background(), targetv1.ApplyRequest{
		Desired:        targetv1.DesiredState{Kind: "kubernetes", Spec: desired, Checksum: sum},
		IdempotencyKey: key(sum),
	}); err != nil || len(cl.applied) != 1 {
		t.Fatalf("apply: %v, applied %d", err, len(cl.applied))
	}
	if err := yaml.Unmarshal([]byte(manifest), &reviewed); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(cl.applied[0], &applied); err != nil {
		t.Fatal(err)
	}
	return reviewed, applied
}

// podContainer returns the container at index i of a pod-spec list
// ("containers" or "initContainers") in a decoded Deployment.
func podContainer(deployment map[string]any, list string, i int) map[string]any {
	pod := deployment["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	return pod[list].([]any)[i].(map[string]any)
}

// ADR-0012 §4 as amended: the release image replaces the named container's
// image and nothing on another repository. The busybox init container and the
// contact sidecar keep their pinned images (the vorhut shape).
func TestNamedContainerApplyLeavesOtherRepositoriesAlone(t *testing.T) {
	reviewed, applied := applyNamed(t, selectedWorkload(t), "sum-named")
	podContainer(reviewed, "containers", 0)["image"] = releaseImage
	if !reflect.DeepEqual(reviewed, applied) {
		t.Fatalf("applied manifest differs from the reviewed one beyond the named image:\nreviewed %v\napplied  %v", reviewed, applied)
	}
}

// migrateWorkload is the kraftsport-coach shape: a migrate init container runs
// the release container's own image, pinned to the running release, before the
// app starts. A sidecar from the same repository rides along too.
func migrateWorkload(t *testing.T) string {
	t.Helper()
	running := "registry.example.test/shop/api:v1.0.0@sha256:" + strings.Repeat("7", 64)
	manifest := strings.Replace(selectedWorkload(t), "image: registry.example.test/shop/api:v1.0.0\n", "image: "+running+"\n", 1)
	manifest = strings.Replace(manifest, "      containers:\n",
		"        - name: migrate\n          image: "+running+"\n          command: [migrate, up]\n      containers:\n", 1)
	manifest = strings.Replace(manifest, "registry.example.test/shop/contact:v3@sha256:"+strings.Repeat("5", 64), running, 1)
	if strings.Count(manifest, running) != 3 {
		t.Fatalf("fixture did not take the running image three times:\n%s", manifest)
	}
	return manifest
}

// ADR-0012 §4 as amended: every container and init container on the named
// container's repository takes the release image, so a migrate init container
// runs the release it migrates for. Everything else stays as reviewed.
func TestNamedContainerApplyMovesItsRepositoryEverywhereInThePod(t *testing.T) {
	reviewed, applied := applyNamed(t, migrateWorkload(t), "sum-migrate")
	for _, c := range []struct {
		list string
		i    int
	}{{"containers", 0}, {"initContainers", 1}, {"containers", 1}} {
		podContainer(reviewed, c.list, c.i)["image"] = releaseImage
	}
	if !reflect.DeepEqual(reviewed, applied) {
		t.Fatalf("applied manifest differs from the reviewed one beyond the release repository:\nreviewed %v\napplied  %v", reviewed, applied)
	}
	if busybox := podContainer(applied, "initContainers", 0)["image"]; busybox == releaseImage {
		t.Fatalf("the busybox init container took the release image")
	}
}

// A container on the release repository takes the release image, so its own
// tag or digest in Git is never deployed and need not be pinned. An init
// container on another repository still must be.
func TestNamedContainerAcceptsAnUnpinnedImageOnItsOwnRepository(t *testing.T) {
	manifest := strings.Replace(migrateWorkload(t), "image: registry.example.test/shop/api:v1.0.0@sha256:"+strings.Repeat("7", 64)+"\n          command: [migrate, up]",
		"image: registry.example.test/shop/api:v1.0.0\n          command: [migrate, up]", 1)
	if _, err := ValidateInlineWorkload(manifest, "shop", "deployment/api", "api"); err != nil {
		t.Fatalf("unpinned migrate on the release repository refused: %v", err)
	}
	other := strings.Replace(manifest, "shop/api:v1.0.0\n          command: [migrate, up]", "shop/migrate:v1.0.0\n          command: [migrate, up]", 1)
	if _, err := ValidateInlineWorkload(other, "shop", "deployment/api", "api"); err == nil || !strings.Contains(err.Error(), "init container migrate: pin its image by digest") {
		t.Fatalf("err = %v, want the unpinned migrate on another repository refused", err)
	}
}

func TestNamedContainerApplyRefusesAMissingContainer(t *testing.T) {
	desired, err := json.Marshal(map[string]any{
		"namespace": "shop", "resource": "deployment/api", "manifest": selectedWorkload(t), "image": releaseImage, "container": "worker",
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := &fakeCluster{}
	_, err = newWith(cl).Apply(context.Background(), targetv1.ApplyRequest{
		Desired:        targetv1.DesiredState{Kind: "kubernetes", Spec: desired, Checksum: "sum-missing"},
		IdempotencyKey: key("missing"),
	})
	// The target reports render failures without detail; planning names the
	// missing container (TestNamedContainerRefusesWhatItCannotPinOrFind).
	if err == nil || len(cl.applied) != 0 {
		t.Fatalf("apply with a missing named container: %v, applied %d", err, len(cl.applied))
	}
}

// The enrolled apps' reviewed manifests, exported from their repositories'
// main branches. nox-intelligence and vorhut are private, so the files are not
// committed here: set ROLLOPS_REAL_MANIFESTS to a directory holding them.
func TestRealWorkloadManifests(t *testing.T) {
	dir := os.Getenv("ROLLOPS_REAL_MANIFESTS")
	if dir == "" {
		t.Skip("ROLLOPS_REAL_MANIFESTS not set")
	}
	pin := "@sha256:" + strings.Repeat("6", 64)
	for _, tt := range []struct {
		file, namespace, resource, container string
		// unpinned are the init and sidecar images the app repo must pin
		// before the workload is accepted; empty means accepted as is.
		unpinned []string
	}{
		{"noxintel-deployment.yaml", "nox-intel", "deployment/noxintel", "noxintel", nil},
		{"klarlabs--klarlabs-site.yaml", "klarlabs", "deployment/klarlabs-site", "site", []string{"ghcr.io/klarlabs-studio/klarlabs-site-contact:latest"}},
		{"vorhut--vorhut-api.yaml", "vorhut", "deployment/vorhut-api", "api", []string{"busybox:1.36"}},
		{"vorhut--vorhut-decision.yaml", "vorhut", "deployment/vorhut-decision", "decision", []string{"busybox:1.36"}},
		{"vorhut--vorhut-executor.yaml", "vorhut", "deployment/vorhut-executor", "executor", []string{"busybox:1.36"}},
		{"vorhut--vorhut-ingestion.yaml", "vorhut", "deployment/vorhut-ingestion", "ingestion", []string{"busybox:1.36"}},
		{"vorhut--vorhut-orchestrator.yaml", "vorhut", "deployment/vorhut-orchestrator", "orchestrator", []string{"busybox:1.36"}},
		{"vorhut--vorhut-processor.yaml", "vorhut", "deployment/vorhut-processor", "processor", []string{"busybox:1.36"}},
		{"vorhut--vorhut-web.yaml", "vorhut", "deployment/vorhut-web", "web", nil},
	} {
		t.Run(tt.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, tt.file))
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := SelectDeployment(raw, tt.namespace, tt.resource)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			_, err = ValidateInlineWorkload(manifest, tt.namespace, tt.resource, tt.container)
			if len(tt.unpinned) == 0 {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "pin its image by digest") {
				t.Fatalf("err = %v, want the unpinned %v refused", err, tt.unpinned)
			}
			for _, image := range tt.unpinned {
				manifest = strings.ReplaceAll(manifest, "image: "+image+"\n", "image: "+image+pin+"\n")
			}
			if _, err := ValidateInlineWorkload(manifest, tt.namespace, tt.resource, tt.container); err != nil {
				t.Fatalf("refused once %v are pinned: %v", tt.unpinned, err)
			}
		})
	}
}
