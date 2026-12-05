package kubernetes

import "testing"

func TestEquivalentApplyObjectsWithDriftExclusions(t *testing.T) {
	const deployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web","namespace":"prod","resourceVersion":"23"},"spec":{"replicas":7,"template":{"spec":{"containers":[{"image":"pinned"}]}}}}`
	const appliedDeployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web","namespace":"prod","resourceVersion":"23"},"spec":{"replicas":2,"template":{"spec":{"containers":[{"image":"pinned"}]}}}}`
	const configMap = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"settings","namespace":"prod"},"data":{"setting":"a"}}`
	const modifiedConfigMap = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"settings","namespace":"prod"},"data":{"setting":"b"}}`
	const live = `{"apiVersion":"v1","kind":"List","items":[` + deployment + `,` + configMap + `]}`
	for _, tc := range []struct {
		name      string
		projected string
		paths     []string
		want      bool
	}{
		{name: "one ignored change and reordered objects", projected: configMap + "\n" + appliedDeployment, paths: []string{"/spec/replicas"}, want: true},
		{name: "dotted path", projected: configMap + "\n" + appliedDeployment, paths: []string{"spec.replicas"}, want: true},
		{name: "no exclusions", projected: configMap + "\n" + appliedDeployment},
		{name: "another object also drifted", projected: modifiedConfigMap + "\n" + appliedDeployment, paths: []string{"/spec/replicas"}},
		{name: "object membership changed", projected: appliedDeployment},
		{name: "duplicate cannot stand for another object", projected: appliedDeployment + "\n" + appliedDeployment},
		{name: "unusable observation", projected: appliedDeployment + "\n{broken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := equivalentApplyObjects(live, tc.projected, tc.paths); got != tc.want {
				t.Fatalf("equivalentApplyObjects = %t, want %t", got, tc.want)
			}
		})
	}
}
