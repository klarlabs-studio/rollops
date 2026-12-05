package kubernetes

import (
	"context"
	"strings"
	"testing"
)

func TestDiff_IgnoreDifferences(t *testing.T) {
	const desired = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web"},"spec":{"replicas":1,"image":"web:v1"}}`
	const onlyReplicas = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web","resourceVersion":"99"},"spec":{"replicas":5,"image":"web:v1"},"status":{"replicas":5}}`
	const imageToo = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web"},"spec":{"replicas":5,"image":"web:v2"}}`
	cl := &fakeCluster{liveObjects: []byte(onlyReplicas), drift: true}
	tgt := &Target{cl: cl, ignore: []string{"/spec/replicas"}}
	diff, err := tgt.diff(context.Background(), []byte(desired))
	if err != nil || strings.TrimSpace(diff) != "" {
		t.Fatalf("ignored-only diff = %q, err=%v", diff, err)
	}

	cl.liveObjects = []byte(imageToo)
	diff, err = tgt.diff(context.Background(), []byte(desired))
	if err != nil || strings.TrimSpace(diff) == "" {
		t.Fatalf("non-ignored diff = %q, err=%v", diff, err)
	}
}

func TestParseIgnore(t *testing.T) {
	got := parseIgnore(spec{"ignoreDifferences": []any{"/spec/replicas", "spec.template.spec.containers.0.image"}})
	if len(got) != 2 || got[0] != "/spec/replicas" {
		t.Fatalf("parseIgnore = %v", got)
	}
}
