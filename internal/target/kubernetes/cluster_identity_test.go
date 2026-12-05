package kubernetes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/security"
)

func TestRegisteredClusterChecksDestinationBeforeWriting(t *testing.T) {
	root := t.TempDir()
	registry := filepath.Join(root, "clusters.yaml")
	kubeconfig := filepath.Join(root, "credentials")
	const uid = "94699a4f-2ad4-43c6-bc87-87ff28360ab6"
	data := "clusters:\n  - name: west\n    context: west-context\n    kubeconfig: " + kubeconfig +
		"\n    namespaceUIDs:\n      shop: " + uid + "\n"
	if err := os.WriteFile(registry, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROLLOPS_CLUSTERS", registry)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	marker := filepath.Join(root, "calls")
	t.Setenv("CALL_LOG", marker)
	t.Setenv("EXPECTED_CONFIG", kubeconfig)
	t.Setenv("SERVER_UID", "another-namespace")
	script := `#!/bin/sh
[ "$1" = "--kubeconfig" ] && [ "$2" = "$EXPECTED_CONFIG" ] && [ "$3" = "--context" ] && [ "$4" = "west-context" ] || exit 1
shift 6
printf '%s\n' "$*" >> "$CALL_LOG"
if [ "$1" = "get" ] && [ "$2" = "namespace" ]; then
    printf '%s' "$SERVER_UID"
fi
`
	if err := os.WriteFile(filepath.Join(root, "kubectl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	target := spec{"resource": "deployment/web", "namespace": "shop", "cluster": "west", "clusterNamespaceUID": uid}
	cc, err := newKubectl(target, "shop/web", security.Confinement{})
	if err != nil {
		t.Fatal(err)
	}
	manifest := []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\n")
	ctx := context.Background()
	if err := cc.Apply(ctx, manifest, applyStamp{}); err == nil {
		t.Fatal("apply accepted a different live namespace identity")
	}
	calls, err := os.ReadFile(marker)
	if err != nil || strings.Contains(string(calls), "apply") {
		t.Fatalf("calls after mismatch = %s, err=%v", calls, err)
	}
	t.Setenv("SERVER_UID", uid)
	if err := cc.Apply(ctx, manifest, applyStamp{}); err != nil {
		t.Fatal(err)
	}
	calls, err = os.ReadFile(marker)
	if err != nil || !strings.Contains(string(calls), "apply") {
		t.Fatalf("calls after match = %s, err=%v", calls, err)
	}
	conf := confineFromEnv(map[string]string{"ROLLOPS_CONFINE_TARGET_CLUSTER": "1"})
	if _, err := newKubectl(target, "shop/web", conf); err == nil {
		t.Fatal("named target resolved with ambient-only cluster confinement")
	}
	target["clusterNamespaceUID"] = "another-namespace"
	if _, err := newKubectl(target, "shop/web", security.Confinement{}); err == nil {
		t.Fatal("changed registry accepted for a persisted target")
	}
}
