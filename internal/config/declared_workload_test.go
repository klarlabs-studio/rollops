package config

import (
	"strings"
	"testing"
)

// ADR-0012 §1: the workload is a file in the same checkout, named by a clean
// repository-relative path, and the container the release image replaces.
func TestDeclaredWorkloadNamesAFileInTheCheckoutAndAContainer(t *testing.T) {
	valid := DeclaredWorkload{Manifest: "deploy/kubernetes/noxintel-deployment.yaml", Container: "noxintel"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid workload refused: %v", err)
	}
	for _, tt := range []struct {
		name   string
		w      DeclaredWorkload
		reason string
	}{
		{"no manifest", DeclaredWorkload{Container: "api"}, "workload manifest"},
		{"an absolute path", DeclaredWorkload{Manifest: "/etc/passwd", Container: "api"}, "repository-relative"},
		{"a path leaving the checkout", DeclaredWorkload{Manifest: "../other/deploy.yaml", Container: "api"}, "repository-relative"},
		{"an unclean path", DeclaredWorkload{Manifest: "deploy/./api.yaml", Container: "api"}, "repository-relative"},
		{"a backslash path", DeclaredWorkload{Manifest: `deploy\api.yaml`, Container: "api"}, "repository-relative"},
		{"not YAML", DeclaredWorkload{Manifest: "deploy/api.json", Container: "api"}, ".yaml or .yml"},
		{"no container", DeclaredWorkload{Manifest: "deploy/api.yaml"}, "workload container"},
		{"an invalid container name", DeclaredWorkload{Manifest: "deploy/api.yaml", Container: "API_1"}, "workload container"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.w.Validate(); err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("err = %v, want a refusal mentioning %q", err, tt.reason)
			}
		})
	}
}
