package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestApplyManifestRetirement(t *testing.T) {
	const manifest = `apiVersion: apps/v1
kind: Deployment
metadata: {name: app}
spec:
  template:
    spec:
      containers:
      - image: example.test/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
---
apiVersion: v1
kind: ConfigMap
metadata: {name: old}
---
apiVersion: v1
kind: Service
metadata: {name: missing}
`
	const owner = "target-owner"
	const rootPath = "/apis/apps/v1/namespaces/shop/deployments/app"
	const configPath = "/api/v1/namespaces/shop/configmaps/old"
	root := strings.NewReplacer("\"apiVersion\":\"v1\"", "\"apiVersion\":\"apps/v1\"",
		"\"kind\":\"ConfigMap\"", "\"kind\":\"Deployment\"", "\"name\":\"old\"", "\"name\":\"app\"").
		Replace(livePruneObject(owner, "root-uid", "123"))
	config := livePruneObject(owner, "config-uid", "456")
	review := targetv1.RetirementReview{
		Present: []ReviewedPrune{
			{Object: PruneObject{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "shop", Name: "app"}, UID: "root-uid", ResourceVersion: "123"},
			{Object: PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "old"}, UID: "config-uid", ResourceVersion: "456"},
		},
		Absent: []PruneObject{{APIVersion: "v1", Kind: "Service", Namespace: "shop", Name: "missing"}},
	}
	cluster := kubectlCluster{namespace: "shop", resource: "deployment/app", pruneOwner: owner, namespaceUID: "namespace-uid"}
	for _, tt := range []struct {
		name       string
		root       string
		config     string
		service    string
		loseReply  bool
		replace    bool
		dropAbsent bool
		cancel     bool
		wantWrites []string
		wantErr    error
	}{
		{name: "root before supporting resource", root: root, config: config, wantWrites: []string{rootPath, configPath}},
		{name: "lost reply after deletion", root: root, config: config, loseReply: true, wantWrites: []string{rootPath, configPath}},
		{name: "restart after root deleted", config: config, wantWrites: []string{configPath}},
		{name: "finished replay"},
		{name: "replacement blocks replay", root: strings.Replace(root, "root-uid", "replacement-uid", 1), config: config, wantErr: ErrPruneChanged},
		{name: "replacement during execution", root: root, config: config, replace: true, wantWrites: []string{rootPath}, wantErr: ErrPruneChanged},
		{name: "changed support blocks the first deletion", root: root, config: strings.Replace(config, "456", "457", 1), wantErr: ErrPruneChanged},
		{name: "absent resource reappears", root: root, config: config, service: "unexpected", wantErr: ErrPruneChanged},
		{name: "omitted inventory", dropAbsent: true, wantErr: ErrPruneChanged},
		{name: "wait for finalizer", root: strings.Replace(root, "\"resourceVersion\"", "\"deletionTimestamp\":\"2026-01-01T00:00:00Z\",\"resourceVersion\"", 1), wantErr: ErrPrunePending},
		{name: "cancelled", cancel: true, wantErr: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			current := map[string]string{"deployments": tt.root, "configmaps": tt.config, "services": tt.service}
			var writes []string
			run := func(_ context.Context, data []byte, args ...string) (string, error) {
				if args[0] == "get" {
					return current[args[1]], nil
				}
				if args[0] != "delete" || len(args) != 5 || args[1] != "--raw" {
					t.Fatalf("unexpected command: %v", args)
				}
				writes = append(writes, args[2])
				var body struct {
					Preconditions     map[string]string
					PropagationPolicy string
				}
				if err := json.Unmarshal(data, &body); err != nil {
					t.Fatal(err)
				}
				switch args[2] {
				case rootPath:
					if body.PropagationPolicy != "Foreground" || body.Preconditions["uid"] != "root-uid" || body.Preconditions["resourceVersion"] != "123" {
						t.Fatalf("root request %+v", body)
					}
					delete(current, "deployments")
					if tt.replace {
						current["deployments"] = strings.Replace(root, "root-uid", "replacement-uid", 1)
					}
					if tt.loseReply {
						return "", errors.New("connection lost after the delete")
					}
				case configPath:
					if body.PropagationPolicy != "Orphan" || body.Preconditions["uid"] != "config-uid" || body.Preconditions["resourceVersion"] != "456" {
						t.Fatalf("support request %+v", body)
					}
					delete(current, "configmaps")
				default:
					t.Fatalf("out-of-scope delete: %s", args[2])
				}
				return "", nil
			}
			approved := review
			if tt.dropAbsent {
				approved.Absent = nil
			}
			err := cluster.applyManifestRetirement(ctx, run, []byte(manifest), approved)
			if !errors.Is(err, tt.wantErr) || !slices.Equal(writes, tt.wantWrites) {
				t.Fatalf("writes = %v, error = %v, want writes %v and error %v", writes, err, tt.wantWrites, tt.wantErr)
			}
		})
	}
}

func TestRetirementProtectsPersistentClaims(t *testing.T) {
	claim := PruneObject{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: "shop", Name: "data"}
	for _, tt := range []struct {
		name, kind, output string
		want               error
	}{
		{name: "manifest claim with independent lifecycle", kind: "Deployment",
			output: `{"metadata":{"namespace":"shop","name":"data"}}`},
		{name: "manifest claim with an owner", kind: "Deployment",
			output: `{"metadata":{"namespace":"shop","name":"data","ownerReferences":[{"kind":"Deployment","uid":"workload-uid"}]}}`,
			want:   ErrPruneChanged},
		{name: "StatefulSet claim with stale root ownership", kind: "StatefulSet",
			output: `{"items":[{"metadata":{"namespace":"shop","name":"data-app-0","ownerReferences":[{"kind":"StatefulSet","uid":"workload-uid"}]}}]}`,
			want:   ErrPruneChanged},
		{name: "StatefulSet claim with Pod ownership", kind: "StatefulSet",
			output: `{"items":[{"metadata":{"namespace":"shop","name":"data-app-0","ownerReferences":[{"kind":"Pod","name":"app-0","uid":"pod-uid"}]}}]}`,
			want:   ErrPruneChanged},
		{name: "unrelated StatefulSet claim", kind: "StatefulSet",
			output: `{"items":[{"metadata":{"namespace":"shop","name":"unrelated","ownerReferences":[{"kind":"Pod","name":"app-other-0","uid":"pod-uid"}]}}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := ReviewedPrune{Object: PruneObject{Kind: tt.kind, Namespace: "shop", Name: "app"}, UID: "workload-uid"}
			run := func(_ context.Context, data []byte, args ...string) (string, error) {
				if args[0] != "get" || args[1] != "persistentvolumeclaims" || len(data) != 0 {
					t.Fatalf("unexpected call: %v", args)
				}
				return tt.output, nil
			}
			if err := checkRetirementClaims(t.Context(), run, root, []PruneObject{claim}); !errors.Is(err, tt.want) {
				t.Fatalf("claim check returned %v, want %v", err, tt.want)
			}
		})
	}
}
