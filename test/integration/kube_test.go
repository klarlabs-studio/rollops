//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

// kubeCluster is the one cluster the live tests may touch: the context an
// operator named in ROLLOPS_IT_KUBE_CONTEXT. The tests create and delete
// namespaces, so kubectl's current context is never used.
type kubeCluster struct{ context string }

// namedCluster skips the test when no context is named. A named context that
// kubectl cannot reach fails the test, since the operator asked for it.
func namedCluster(t *testing.T) kubeCluster {
	t.Helper()
	name, ok := kubeContextFrom(os.Getenv)
	if !ok {
		t.Skipf("%s not set; name a disposable cluster's context to run the Kubernetes tests", kubeContextEnv)
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Fatalf("%s=%q, but kubectl is not available: %v", kubeContextEnv, name, err)
	}
	cluster := kubeCluster{context: name}
	if _, err := cluster.kubectl(t.Context(), "get", "namespaces", "-o", "name"); err != nil {
		t.Fatalf("%s=%q is not reachable: %v", kubeContextEnv, name, err)
	}
	return cluster
}

// kubectl runs kubectl against the named context and returns its stdout.
func (c kubeCluster) kubectl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context", c.context}, args...)...)
	out, err := cmd.Output()
	if exitErr := (*exec.ExitError)(nil); errors.As(err, &exitErr) {
		err = fmt.Errorf("%w: %s", err, exitErr.Stderr)
	}
	return string(out), err
}

// temporaryNamespace creates ns on the named cluster and deletes it when the
// test ends. It fails rather than adopting a namespace that already exists, so
// cleanup can only ever delete what the test created.
func (c kubeCluster) temporaryNamespace(t *testing.T, ns string) {
	t.Helper()
	if _, err := c.kubectl(t.Context(), "create", "namespace", ns); err != nil {
		t.Fatalf("create namespace %s: %v", ns, err)
	}
	t.Cleanup(func() {
		_, _ = c.kubectl(context.Background(), "delete", "namespace", ns, "--wait=false")
	})
}
