package kubernetes

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestReviewManifestRetirement(t *testing.T) {
	const workload = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: app}
spec:
  template:
    spec:
      containers:
      - image: example.test/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data}
---
apiVersion: v1
kind: Service
metadata: {name: app}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: old}
`
	const owner = "target-owner"
	base := livePruneObject(owner, "original-uid", "821")
	deployment := strings.NewReplacer("\"apiVersion\":\"v1\"", "\"apiVersion\":\"apps/v1\"",
		"\"kind\":\"ConfigMap\"", "\"kind\":\"Deployment\"", "\"name\":\"old\"", "\"name\":\"app\"").Replace(base)
	cluster := kubectlCluster{namespace: "shop", resource: "deployment/app", pruneOwner: owner}

	for _, tt := range []struct {
		name                string
		manifest            string
		statefulSetResponse string
		configState         string
		cancelled           bool
		wantErr             error
		wantReads           []string
	}{
		{name: "owned and absent objects", manifest: workload, configState: base,
			wantReads: []string{"deployments app", "configmaps old", "services app", "persistentvolumeclaims data"}},
		{name: "unowned object blocks review", manifest: workload, configState: strings.Replace(base, owner, "different-owner", 1),
			wantReads: []string{"deployments app", "configmaps old"}, wantErr: ErrPruneChanged},
		{name: "terminating object blocks review", manifest: workload,
			configState: strings.Replace(base, "\"resourceVersion\"", "\"deletionTimestamp\":\"2026-01-01T00:00:00Z\",\"resourceVersion\"", 1),
			wantReads:   []string{"deployments app", "configmaps old"}, wantErr: ErrPrunePending},
		{name: "namespace escape", manifest: strings.Replace(workload, "{name: old}", "{name: old, namespace: other}", 1), wantErr: ErrPruneChanged},
		{name: "different workload", manifest: strings.Replace(workload, "{name: app}", "{name: other}", 1), wantErr: ErrPruneChanged},
		{name: "cancelled before review", manifest: workload, cancelled: true, wantErr: context.Canceled},
		{name: "StatefulSet must retain its claims", manifest: strings.Replace(workload, "kind: Deployment", "kind: StatefulSet", 1),
			statefulSetResponse: strings.Replace(strings.Replace(deployment, "\"Deployment\"", "\"StatefulSet\"", 1), "\"metadata\"",
				"\"spec\":{\"persistentVolumeClaimRetentionPolicy\":{\"whenDeleted\":\"Delete\"}},\"metadata\"", 1),
			wantReads: []string{"statefulsets app"}, wantErr: ErrPruneChanged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			var reads []string
			run := func(_ context.Context, data []byte, args ...string) (string, error) {
				if len(data) != 0 || len(args) != 8 || args[0] != "get" ||
					!reflect.DeepEqual(args[3:], []string{"-n", "shop", "--ignore-not-found", "-o", "json"}) {
					t.Fatalf("unexpected Kubernetes operation: %v", args)
				}
				read := strings.Join(args[1:3], " ")
				reads = append(reads, read)
				switch read {
				case "deployments app":
					return deployment, nil
				case "statefulsets app":
					return tt.statefulSetResponse, nil
				case "configmaps old":
					return tt.configState, nil
				case "services app", "persistentvolumeclaims data":
					return "", nil
				default:
					t.Fatalf("unexpected resource: %s", read)
					return "", nil
				}
			}
			target := cluster
			if tt.statefulSetResponse != "" {
				target.resource = "statefulset/app"
			}
			review, err := target.reviewManifestRetirement(ctx, run, []byte(tt.manifest))
			if !errors.Is(err, tt.wantErr) || !reflect.DeepEqual(reads, tt.wantReads) {
				t.Fatalf("review = %+v, reads = %v, error = %v", review, reads, err)
			}
			if tt.wantErr != nil {
				if len(review.Present) != 0 || len(review.Absent) != 0 || len(review.Retained) != 0 {
					t.Fatalf("partial review on error: %+v", review)
				}
				return
			}
			want := targetv1.RetirementReview{
				Present: []ReviewedPrune{
					{Object: PruneObject{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "shop", Name: "app"}, UID: "original-uid", ResourceVersion: "821"},
					{Object: PruneObject{APIVersion: "v1", Kind: "ConfigMap", Namespace: "shop", Name: "old"}, UID: "original-uid", ResourceVersion: "821"},
				},
				Absent:   []PruneObject{{APIVersion: "v1", Kind: "Service", Namespace: "shop", Name: "app"}},
				Retained: []PruneObject{{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: "shop", Name: "data"}},
			}
			if !reflect.DeepEqual(review, want) {
				t.Fatalf("review = %+v, want %+v", review, want)
			}
		})
	}
}
