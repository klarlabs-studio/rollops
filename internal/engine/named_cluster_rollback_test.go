package engine

import (
	"encoding/json"
	"errors"
	"testing"

	"go.klarlabs.de/rollops/internal/rollout"
)

func TestReviewedRollbackKeepsNamedKubernetesDestination(t *testing.T) {
	inline := func(alias, uid string) rollout.Manifest {
		spec, err := json.Marshal(map[string]string{
			"cluster": alias, "clusterNamespaceUID": uid, "namespace": "shop", "resource": "deployment/web",
		})
		if err != nil {
			t.Fatal(err)
		}
		return rollout.Manifest{Kind: "kubernetes", Spec: spec}
	}
	live := inline("west", "west-namespace")
	for _, tc := range []struct {
		name      string
		old       rollout.Manifest
		permitted bool
	}{
		{name: "same destination", old: live, permitted: true},
		{name: "different registration", old: inline("east", "west-namespace")},
		{name: "recreated namespace", old: inline("west", "new-namespace")},
		{name: "ambient destination", old: inline("", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStoredRollback(live, tc.old)
			if tc.permitted && err != nil || !tc.permitted && !errors.Is(err, ErrDeploymentState) {
				t.Fatalf("permitted=%v, error=%v", tc.permitted, err)
			}
		})
	}
}
