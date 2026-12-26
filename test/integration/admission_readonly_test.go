//go:build integration

package integration

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
)

const (
	probeBuilder    = "https://builder.example.test/slsa@v1"
	probeRepository = "https://github.com/example/admission-probe"
	registryImage   = "registry:2.8.3@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373" // as docker-compose.test.yml
)

// TestAdmission_ReadOnlyRoot admits a signed, attested image from a private
// registry the way production does: inside the rollopsd image, as the pod's
// user, on a read-only root filesystem whose only writable paths are the
// emptyDir mounts in deploy/kubernetes/rollopsd-deployment.yaml.
//
// v1.1.0 shipped with admission refusing every declaration for two reasons
// no unit test could see: cosign could not create ~/.sigstore on the
// read-only root, and it had no credentials for a private package. This test
// fails on either, and on the next path cosign or anything else in admission
// needs to write.
//
// ROLLOPS_ADMISSION_IMAGE names the rollopsd image to test (CI builds it from
// the checkout). ROLLOPS_ADMISSION_MANIFEST overrides the manifest. Signing
// records an entry in the public Rekor log for a throwaway key, as
// run.sh's cosign setup already does.
func TestAdmission_ReadOnlyRoot(t *testing.T) {
	image := os.Getenv("ROLLOPS_ADMISSION_IMAGE")
	if image == "" {
		t.Skip("ROLLOPS_ADMISSION_IMAGE not set")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	pod := readPodContract(t, getenv("ROLLOPS_ADMISSION_MANIFEST", "../../deploy/kubernetes/rollopsd-deployment.yaml"))
	if !pod.readOnlyRoot {
		t.Fatal("the rollopsd container no longer sets readOnlyRootFilesystem; this test assumes it")
	}

	work := t.TempDir()
	dirs := map[string]string{}
	for _, d := range []string{"auth", "keys", "probe"} {
		dirs[d] = filepath.Join(work, d)
		if err := os.MkdirAll(dirs[d], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	port := freePort(t)
	registry := "localhost:" + strconv.Itoa(port)
	name := "rollops-admission-registry-" + strconv.Itoa(port)
	// Registry storage is a named volume, not a bind mount: the registry runs
	// as root, and files it wrote into the test's temp dir could not be
	// removed by the test afterwards. Cleanups run last-in first-out, so the
	// container is gone before its volume is removed.
	dirs["data"] = name
	mustDocker(t, "volume", "create", name)
	t.Cleanup(func() { _ = exec.Command("docker", "volume", "rm", "-f", name).Run() })
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	// Publish, sign and attest while the registry is open, then restart it
	// with authentication over the same storage: the image becomes private
	// without the test ever handing a credential to docker or cosign itself.
	startRegistry(t, name, port, dirs, false)
	locator := pushImage(t, image, registry)
	commit := strings.Repeat("ab", 20)
	signAndAttest(t, image, name, dirs["keys"], locator, commit)

	user, password := randomHex(t), randomHex(t)
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirs["auth"], "htpasswd"), []byte(user+":"+string(hash)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustDocker(t, "rm", "-f", name)
	startRegistry(t, name, port, dirs, true)

	buildProbe(t, dirs["probe"])

	t.Run("a private image without credentials is refused", func(t *testing.T) {
		out, err := runProbe(t, image, name, pod, dirs, registry, locator, commit, nil)
		if err == nil {
			t.Fatalf("admitted without registry credentials; the registry is not private:\n%s", out)
		}
		if strings.Contains(out, "read-only file system") {
			t.Fatalf("admission needs a writable path the manifest does not mount:\n%s", out)
		}
	})
	t.Run("a private image with credentials is admitted", func(t *testing.T) {
		out, err := runProbe(t, image, name, pod, dirs, registry, locator, commit,
			map[string]string{"ROLLOPS_REGISTRY_USER": user, "ROLLOPS_REGISTRY_TOKEN": password})
		if err != nil {
			t.Fatalf("refused: %v\n%s", err, out)
		}
		if !strings.Contains(out, "admitted: built by "+probeBuilder) {
			t.Fatalf("unexpected verdict:\n%s", out)
		}
		if strings.Contains(out, password) {
			t.Fatal("the probe output carries the registry password")
		}
	})
}

// podContract is what the manifest promises the container.
type podContract struct {
	runAsUser    int
	readOnlyRoot bool
	writable     []string // emptyDir mount paths
}

func readPodContract(t *testing.T, path string) podContract {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type mount struct {
		Name      string `yaml:"name"`
		MountPath string `yaml:"mountPath"`
	}
	var doc struct {
		Kind     string `yaml:"kind"`
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
		Spec struct {
			Template struct {
				Spec struct {
					SecurityContext struct {
						RunAsUser int `yaml:"runAsUser"`
					} `yaml:"securityContext"`
					Containers []struct {
						Name            string `yaml:"name"`
						SecurityContext struct {
							ReadOnlyRootFilesystem bool `yaml:"readOnlyRootFilesystem"`
						} `yaml:"securityContext"`
						VolumeMounts []mount `yaml:"volumeMounts"`
					} `yaml:"containers"`
					Volumes []struct {
						Name     string    `yaml:"name"`
						EmptyDir *struct{} `yaml:"emptyDir"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		doc.Kind = ""
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if doc.Kind != "Deployment" || doc.Metadata.Name != "rollopsd" {
			continue
		}
		spec := doc.Spec.Template.Spec
		empty := map[string]bool{}
		for _, v := range spec.Volumes {
			if v.EmptyDir != nil {
				empty[v.Name] = true
			}
		}
		for _, c := range spec.Containers {
			if c.Name != "rollopsd" {
				continue
			}
			pc := podContract{runAsUser: spec.SecurityContext.RunAsUser, readOnlyRoot: c.SecurityContext.ReadOnlyRootFilesystem}
			for _, m := range c.VolumeMounts {
				if empty[m.Name] {
					pc.writable = append(pc.writable, m.MountPath)
				}
			}
			if pc.runAsUser == 0 {
				t.Fatal("the manifest sets no non-root runAsUser")
			}
			return pc
		}
	}
	t.Fatalf("no rollopsd Deployment container in %s", path)
	return podContract{}
}

func startRegistry(t *testing.T, name string, port int, dirs map[string]string, private bool) {
	t.Helper()
	addr := ":" + strconv.Itoa(port)
	args := []string{"run", "-d", "--name", name,
		"-p", "127.0.0.1:" + strconv.Itoa(port) + addr,
		"-e", "REGISTRY_HTTP_ADDR=" + addr,
		"-v", dirs["data"] + ":/var/lib/registry"}
	if private {
		args = append(args,
			"-e", "REGISTRY_AUTH=htpasswd",
			"-e", "REGISTRY_AUTH_HTPASSWD_REALM=admission-probe",
			"-e", "REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd",
			"-v", dirs["auth"]+":/auth:ro")
	}
	mustDocker(t, append(args, registryImage)...)

	want := http.StatusOK
	if private {
		want = http.StatusUnauthorized
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/v2/")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("registry did not answer /v2/ with %d (last error %v)", want, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// pushImage publishes the rollopsd image itself as the artifact under test:
// it is already present, so nothing else is pulled.
func pushImage(t *testing.T, image, registry string) string {
	t.Helper()
	tag := registry + "/admission-probe:candidate"
	mustDocker(t, "tag", image, tag)
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", tag).Run() })
	mustDocker(t, "push", "--quiet", tag)
	out := mustDocker(t, "inspect", "--format", "{{range .RepoDigests}}{{println .}}{{end}}", tag)
	for _, d := range strings.Fields(out) {
		if strings.HasPrefix(d, registry+"/admission-probe@") {
			return d
		}
	}
	t.Fatalf("no digest for %s in %q", tag, out)
	return ""
}

// signAndAttest uses the cosign inside the image under test, so the host
// needs nothing but docker.
func signAndAttest(t *testing.T, image, registryName, keys, locator, commit string) {
	t.Helper()
	predicate := map[string]any{
		"buildDefinition": map[string]any{
			"buildType": "https://builder.example.test/build@v1",
			"resolvedDependencies": []map[string]any{{
				"uri":    "git+" + probeRepository + "@refs/heads/main",
				"digest": map[string]string{"gitCommit": commit},
			}},
		},
		"runDetails": map[string]any{"builder": map[string]string{"id": probeBuilder}},
	}
	raw, err := json.Marshal(predicate)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keys, "predicate.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cosign := func(args ...string) {
		t.Helper()
		run := append([]string{"run", "--rm", "--network", "container:" + registryName,
			"--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
			"-e", "HOME=/work", "-e", "COSIGN_PASSWORD=", "-v", keys + ":/work", "-w", "/work",
			"--entrypoint", "cosign", image}, args...)
		mustDocker(t, run...)
	}
	cosign("generate-key-pair")
	cosign("sign", "--key", "cosign.key", "--yes", "--allow-http-registry", locator)
	cosign("attest", "--key", "cosign.key", "--yes", "--allow-http-registry",
		"--type", "slsaprovenance1", "--predicate", "predicate.json", locator)
}

func buildProbe(t *testing.T, dir string) {
	t.Helper()
	arch := strings.TrimSpace(mustDocker(t, "version", "--format", "{{.Server.Arch}}"))
	cmd := exec.Command("go", "build", "-tags", "integration", "-o", filepath.Join(dir, "admissionprobe"), "./admissionprobe")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build probe: %v\n%s", err, out)
	}
}

// runProbe starts admission in the image as the manifest runs it. Secrets
// reach the container by name (-e NAME), with values only in this process's
// environment, never on the docker command line.
func runProbe(t *testing.T, image, registryName string, pod podContract, dirs map[string]string,
	registry, locator, commit string, secrets map[string]string) (string, error) {
	t.Helper()
	args := []string{"run", "--rm", "--read-only",
		"--network", "container:" + registryName,
		"--user", fmt.Sprintf("%d:%d", pod.runAsUser, pod.runAsUser)}
	for _, path := range pod.writable {
		// fsGroup makes an emptyDir writable to the pod's user; 1777 stands in.
		args = append(args, "--mount", "type=tmpfs,destination="+path+",tmpfs-mode=1777")
	}
	args = append(args,
		"-v", dirs["probe"]+":/probe:ro",
		"-v", filepath.Join(dirs["keys"], "cosign.pub")+":/keys/cosign.pub:ro",
		"-e", "ROLLOPS_COSIGN_KEY=/keys/cosign.pub",
		"-e", "ROLLOPS_PROVENANCE_BUILDERS="+strings.TrimSuffix(probeBuilder, "v1"),
		"-e", "ROLLOPS_CATALOG_IMAGE_REGISTRIES="+registry,
		"-e", "ROLLOPS_REGISTRY_CREDENTIAL_HOST="+registry)
	env := os.Environ()
	for k, v := range secrets {
		args = append(args, "-e", k)
		env = append(env, k+"="+v)
	}
	args = append(args, "--entrypoint", "/probe/admissionprobe", image, locator, commit, probeRepository)
	cmd := exec.Command("docker", args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	t.Logf("probe:\n%s", out)
	return string(out), err
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return string(out)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
