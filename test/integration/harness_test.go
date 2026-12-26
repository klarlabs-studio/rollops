package integration

// These checks run in every `go test ./...`, without the integration tag: they
// read the harness source rather than a cluster. The live tests create and
// delete namespaces, so the only cluster they may reach is the one an operator
// names in ROLLOPS_IT_KUBE_CONTEXT. Whatever kubectl's current context happens
// to be (possibly production) must never be used.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// kubeContextEnv names the one kube context the live tests may touch.
const kubeContextEnv = "ROLLOPS_IT_KUBE_CONTEXT"

// kubeContextFrom returns the context the operator named, and false when none
// was named, which means the Kubernetes tests must skip.
func kubeContextFrom(getenv func(string) string) (string, bool) {
	name := strings.TrimSpace(getenv(kubeContextEnv))
	return name, name != ""
}

// kubectlFunc is the one function allowed to start kubectl. It always passes
// --context with the named context.
const kubectlFunc = "kubectl"

func TestKubernetesTestsNeedANamedContext(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string
		ok    bool
	}{
		{value: "", ok: false},
		{value: "  ", ok: false},
		{value: "minikube", want: "minikube", ok: true},
		{value: " rollops-it ", want: "rollops-it", ok: true},
	} {
		got, ok := kubeContextFrom(func(key string) string {
			if key != kubeContextEnv {
				t.Fatalf("read %s, want %s", key, kubeContextEnv)
			}
			return tc.value
		})
		if got != tc.want || ok != tc.ok {
			t.Errorf("%q: got (%q, %t), want (%q, %t)", tc.value, got, ok, tc.want, tc.ok)
		}
	}
}

func TestTheHarnessStartsKubectlOnlyWithTheNamedContext(t *testing.T) {
	files := harnessFiles(t)
	for path, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			decl, ok := n.(*ast.FuncDecl)
			if !ok {
				return true
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if ok && startsKubectl(call) && decl.Name.Name != kubectlFunc {
					t.Errorf("%s: %s starts kubectl directly; use %s, which passes --context", path, decl.Name.Name, kubectlFunc)
				}
				return true
			})
			return false
		})
	}
}

func TestTheHarnessNeverChoosesAContextItself(t *testing.T) {
	for path, file := range harnessFiles(t) {
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			for _, word := range []string{"minikube", "current-context"} {
				if strings.Contains(text, word) {
					t.Errorf("%s: literal %q names a context; take it from %s", path, word, kubeContextEnv)
				}
			}
			return true
		})
	}
}

func TestTheHarnessScriptOffersOnlyTheTestKey(t *testing.T) {
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	// An ssh agent with several keys offers them first and sshd stops at
	// MaxAuthTries before it sees the test key.
	if !strings.Contains(string(script), "-o IdentitiesOnly=yes") {
		t.Error("run.sh: the sshd wait must pass -o IdentitiesOnly=yes")
	}
	// IdentitiesOnly still lets ssh ask the agent for the named key; with no
	// agent at all, only the key file can be offered (#352).
	if !strings.Contains(string(script), "-o IdentityAgent=none") {
		t.Error("run.sh: the sshd wait must pass -o IdentityAgent=none")
	}
	if strings.Contains(string(script), "kubectl") {
		t.Error("run.sh: must not call kubectl; the Go tests reach the named context only")
	}
}

// harnessFiles parses every Go file in this directory, whatever its build tag.
func harnessFiles(t *testing.T) map[string]*ast.File {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]*ast.File, len(paths))
	fset := token.NewFileSet()
	for _, path := range paths {
		if path == "harness_test.go" {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files[path] = file
	}
	if len(files) == 0 {
		t.Fatal("no harness files found")
	}
	return files
}

// startsKubectl reports an exec.Command or exec.CommandContext call whose
// program is the literal "kubectl".
func startsKubectl(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Name != "exec" || (sel.Sel.Name != "Command" && sel.Sel.Name != "CommandContext") {
		return false
	}
	for _, arg := range call.Args {
		if lit, ok := arg.(*ast.BasicLit); ok && lit.Value == `"kubectl"` {
			return true
		}
	}
	return false
}

// The harness's servers carry well-known credentials on purpose (an FTP login,
// Vault's dev root token). Published on every interface, which is Docker's
// default, they were reachable from the network for as long as a run kept
// them up. Every published port binds to loopback.
func TestTheHarnessPublishesPortsOnLoopbackOnly(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.test.yml")
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Ports []string `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	published := 0
	for name, svc := range compose.Services {
		for _, port := range svc.Ports {
			published++
			if !strings.HasPrefix(port, "127.0.0.1:") {
				t.Errorf("service %s publishes %q on every interface; write 127.0.0.1:%s", name, port, port)
			}
		}
	}
	if published == 0 {
		t.Fatal("no published ports found: the compose file's shape changed under this test")
	}
}

// The dev Vault's root token is drawn at random for each run, never written
// down: not in the compose file, not in run.sh, not as a fallback in a test.
// A token in a header is what the secret scan rightly flags, and a fixed one
// would open any dev Vault left running (#409).
func TestTheDevVaultTokenIsRandomPerRun(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.test.yml")
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Environment []string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	// No default: an empty one is still read as a credential with a literal
	// fallback, and ":?" would make compose refuse the teardown command
	// run.sh prints when the variable is unset. Unset, compose substitutes
	// an empty token and Vault dev mode picks a random one.
	want := "VAULT_DEV_ROOT_TOKEN_ID=${ROLLOPS_IT_VAULT_TOKEN}"
	found := false
	for _, env := range compose.Services["vault"].Environment {
		if strings.HasPrefix(env, "VAULT_DEV_ROOT_TOKEN_ID=") {
			found = env == want
		}
	}
	if !found {
		t.Errorf("the vault service must take its root token from run.sh: write %q", want)
	}

	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(script)
	for _, want := range []string{
		`ROLLOPS_IT_VAULT_TOKEN="$(od -An -tx1 -N16 /dev/urandom | tr -d ' \n')"`,
		"export ROLLOPS_IT_VAULT_TOKEN",
		`VAULT_TOKEN="$ROLLOPS_IT_VAULT_TOKEN"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("run.sh must contain %q", want)
		}
	}
	// The header goes to curl on stdin (-H @-), so the token is not in its
	// arguments either, where any local user can read it.
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, "X-Vault-Token") && !strings.Contains(line, "printf") {
			t.Errorf("run.sh passes the Vault token as an argument: %q", strings.TrimSpace(line))
		}
	}

	tests, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range tests {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(src), `getenv("VAULT_TOKEN", "`) && !strings.Contains(string(src), `getenv("VAULT_TOKEN", "")`) {
			t.Errorf("%s falls back to a fixed Vault token", f)
		}
	}
}
