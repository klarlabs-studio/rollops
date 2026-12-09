package reconcile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/git"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

const workloadPath = "deploy/api.yaml"

// newGitRepoWith commits several files at once, so a declaration and the
// workload file it names arrive in the same commit.
func newGitRepoWith(t *testing.T, files map[string]string) *git.Source {
	t.Helper()
	bare := t.TempDir()
	gitRun(t, bare, "init", "--bare", "-b", "main")
	work := t.TempDir()
	gitRun(t, work, "init", "-b", "main")
	gitRun(t, work, "remote", "add", "origin", bare)
	for rel, content := range files {
		mustWatch(t, os.MkdirAll(filepath.Dir(filepath.Join(work, rel)), 0o755))
		mustWatch(t, os.WriteFile(filepath.Join(work, rel), []byte(content), 0o644))
	}
	gitRun(t, work, "add", ".")
	gitRun(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "init")
	gitRun(t, work, "push", "-u", "origin", "main")
	return git.Open(work, "main", git.Auth{})
}

func workloadFileFor(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "target", "kubernetes", "testdata", "workload-file.yaml"))
	mustWatch(t, err)
	return strings.ReplaceAll(string(raw), "namespace: shop", "namespace: staging")
}

func declarationWithWorkload(workload string) string {
	return fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","strategy":"rolling",`+
		`"release":{"version":"1.1.0","source":{"provider":"git","repository":"https://example.test/team/api",`+
		`"revision":"0123456789abcdef0123456789abcdef01234567"},"artifacts":[{"role":"app","kind":"oci-image",`+
		`"locator":"registry.example.test/team/api@%s"}]}%s}`, digest.Of([]byte("declared image")), workload)
}

// cutoverWatchDeclaring is a watch over a binding the v1 cutover enrolled:
// ref, namespace and resource, no manifest. Its repository declares an image
// release and, beside it, the workload the release deploys into.
func cutoverWatchDeclaring(t *testing.T, workload string, files map[string]string) declaredWatch {
	t.Helper()
	d := newDeclaredWatchOf(t, &stubAdmission{}, "")
	files["apps/web.yaml"] = declarationWithWorkload(workload)
	d.src = newGitRepoWith(t, files)
	d.w.repos[0].src = d.src
	return d
}

func (d declaredWatch) bindingEvents(t *testing.T) int {
	t.Helper()
	events, err := d.db.Events().ForAggregate(t.Context(), event.AggregateEnvironment, string(d.env.ID), port.Page{})
	mustWatch(t, err)
	n := 0
	for _, e := range events {
		if e.Type == event.EnvironmentBindingDeclared {
			n++
		}
	}
	return n
}

// ADR-0012: a Git merge alone moves an image release onto a workload the
// cutover enrolled. The declared Deployment is projected onto the binding,
// recording the commit, and the release image replaces the named container.
func TestCatalogWatchDeclaresTheWorkloadThenDeploysTheImageRelease(t *testing.T) {
	file := workloadFileFor(t)
	d := cutoverWatchDeclaring(t, `,"workload":{"manifest":"`+workloadPath+`","container":"api"}`, map[string]string{workloadPath: file})
	d.allowDeclare()

	if out := d.tick(t); out.Err != nil || len(d.target.applied) != 1 {
		t.Fatalf("declared workload and release did not deploy: %+v, applies %d", out, len(d.target.applied))
	}
	want, err := kubernetes.SelectDeployment([]byte(file), "staging", "deployment/api")
	mustWatch(t, err)
	var spec struct{ Manifest, Image, Container, Namespace, Resource string }
	mustWatch(t, json.Unmarshal(d.target.applied[0].Spec, &spec))
	image := "registry.example.test/team/api@" + digest.Of([]byte("declared image")).String()
	if spec.Manifest != want || spec.Image != image || spec.Container != "api" || spec.Namespace != "staging" || spec.Resource != "deployment/api" {
		t.Fatalf("planned target spec = %+v, want the declared workload with container api and image %s", spec, image)
	}

	env, err := d.db.Environments().Get(t.Context(), d.env.ID)
	mustWatch(t, err)
	binding := env.Targets[0]
	manifest, err := binding.Config["manifest"].Resolve(nil)
	mustWatch(t, err)
	container, err := binding.Config["container"].Resolve(nil)
	mustWatch(t, err)
	head, err := d.src.Head(t.Context())
	mustWatch(t, err)
	if manifest != want || container != "api" ||
		binding.Labels[deploy.AnnotationDeclaredIn] != "https://example.test/team/api#"+workloadPath ||
		binding.Labels[deploy.AnnotationDeclaredAt] != head {
		t.Fatalf("binding = %+v, labels %v; want the declared workload from %s", binding.Config, binding.Labels, head)
	}
	if n := d.bindingEvents(t); n != 1 {
		t.Fatalf("binding declared %d times, want once", n)
	}

	// The same workload declared again writes nothing (INV-015).
	if out := d.tick(t); out.Err != nil {
		t.Fatalf("second tick: %v", out.Err)
	}
	if n := d.bindingEvents(t); n != 1 {
		t.Fatalf("an unchanged workload was declared again: %d events", n)
	}
}

func TestCatalogWatchRefusesAWorkloadWithoutTheDeclareGrant(t *testing.T) {
	d := cutoverWatchDeclaring(t, `,"workload":{"manifest":"`+workloadPath+`","container":"api"}`, map[string]string{workloadPath: workloadFileFor(t)})

	if out := d.tick(t); out.Err == nil || len(d.target.applied) != 0 {
		t.Fatalf("workload declared without catalog.declare: %+v, applies %d", out, len(d.target.applied))
	}
	env, err := d.db.Environments().Get(t.Context(), d.env.ID)
	mustWatch(t, err)
	if _, has := env.Targets[0].Config["manifest"]; has || d.bindingEvents(t) != 0 {
		t.Fatalf("binding changed without the grant: %+v", env.Targets[0].Config)
	}
}

func TestCatalogWatchRefusesAWorkloadItCannotDeploy(t *testing.T) {
	for _, tt := range []struct {
		name, workload, reason string
		files                  map[string]string
	}{
		{"a missing file", `,"workload":{"manifest":"deploy/missing.yaml","container":"api"}`, "workload", map[string]string{}},
		{"another workload", `,"workload":{"manifest":"` + workloadPath + `","container":"api"}`, "no apps/v1 Deployment",
			map[string]string{workloadPath: strings.ReplaceAll(workloadFileFor(t), "name: api\n  namespace: staging\n  labels", "name: web\n  namespace: staging\n  labels")}},
		{"an unpinned sidecar", `,"workload":{"manifest":"` + workloadPath + `","container":"api"}`, "pin its image by digest",
			map[string]string{workloadPath: strings.Replace(workloadFileFor(t), "contact:v3@sha256:"+strings.Repeat("5", 64), "contact:latest", 1)}},
		{"a path leaving the checkout", `,"workload":{"manifest":"../api.yaml","container":"api"}`, "repository-relative", map[string]string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := cutoverWatchDeclaring(t, tt.workload, tt.files)
			d.allowDeclare()
			out := d.tick(t)
			if out.Err == nil || !strings.Contains(out.Err.Error(), tt.reason) || len(d.target.applied) != 0 {
				t.Fatalf("tick = %v, applies %d; want a refusal mentioning %q", out.Err, len(d.target.applied), tt.reason)
			}
			if d.bindingEvents(t) != 0 {
				t.Fatal("a refused workload changed the binding")
			}
		})
	}
}

// vorhut's watch reads its declarations as a catalog batch. Each entry's
// workload is projected before its release is resolved, exactly as for a
// single declaration; v1.2.0 skipped this, so a batch accepted the workload
// field and then planned the image release without it.
func TestCatalogBatchDeclaresEachWorkloadThenDeploysTheImageRelease(t *testing.T) {
	file := workloadFileFor(t)
	d := cutoverWatchDeclaring(t, `,"workload":{"manifest":"`+workloadPath+`","container":"api"}`, map[string]string{workloadPath: file})
	d.allowDeclare()
	d.w.repos[0].spec.CatalogBatch = []CatalogBatchEntry{{Environment: d.env.ID, Path: "apps/web.yaml"}}

	out := d.w.Tick(t.Context())
	if len(out) != 1 || out[0].Err != nil || len(d.target.applied) != 1 {
		t.Fatalf("batch did not deploy the declared workload: %+v, applies %d", out, len(d.target.applied))
	}
	want, err := kubernetes.SelectDeployment([]byte(file), "staging", "deployment/api")
	mustWatch(t, err)
	var spec struct{ Manifest, Image, Container string }
	mustWatch(t, json.Unmarshal(d.target.applied[0].Spec, &spec))
	if spec.Manifest != want || spec.Container != "api" || spec.Image != "registry.example.test/team/api@"+digest.Of([]byte("declared image")).String() {
		t.Fatalf("batch planned %+v, want the declared workload with container api and the release image", spec)
	}
	if n := d.bindingEvents(t); n != 1 {
		t.Fatalf("binding declared %d times, want once", n)
	}
	if again := d.w.Tick(t.Context()); len(again) != 1 || again[0].Err != nil || d.bindingEvents(t) != 1 {
		t.Fatalf("second batch tick: %+v, events %d", again, d.bindingEvents(t))
	}
}

func TestCatalogBatchRefusesAWorkloadItCannotDeploy(t *testing.T) {
	d := cutoverWatchDeclaring(t, `,"workload":{"manifest":"`+workloadPath+`","container":"api"}`,
		map[string]string{workloadPath: strings.Replace(workloadFileFor(t), "contact:v3@sha256:"+strings.Repeat("5", 64), "contact:latest", 1)})
	d.allowDeclare()
	d.w.repos[0].spec.CatalogBatch = []CatalogBatchEntry{{Environment: d.env.ID, Path: "apps/web.yaml"}}

	out := d.w.Tick(t.Context())
	if len(out) != 1 || out[0].Err == nil || !strings.Contains(out[0].Err.Error(), "pin its image by digest") || len(d.target.applied) != 0 || d.bindingEvents(t) != 0 {
		t.Fatalf("batch with an unpinned sidecar: %+v, applies %d, events %d", out, len(d.target.applied), d.bindingEvents(t))
	}
}
