package trafficrouting

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
)

// fakeKubectl records calls and serves a canned HTTPRoute for `get`.
type fakeKubectl struct {
	routeJSON string
	patchBody string
	getArgs   []string
	patchArgs []string
}

func (f *fakeKubectl) run(_ context.Context, _ []byte, args ...string) (string, error) {
	switch args[0] {
	case "get":
		f.getArgs = args
		return f.routeJSON, nil
	case "patch":
		f.patchArgs = args
		// capture the -p body (last arg after --type=json -p)
		for i, a := range args {
			if a == "-p" && i+1 < len(args) {
				f.patchBody = args[i+1]
			}
		}
		return "", nil
	}
	return "", nil
}

const routeTwoRefs = `{"metadata":{"resourceVersion":"123"},"spec":{"rules":[{"backendRefs":[{"name":"web-stable"},{"name":"web-canary"}]}]}}`

func TestGatewayRouter_SetWeight_PatchesByName(t *testing.T) {
	fk := &fakeKubectl{routeJSON: routeTwoRefs}
	r := &gatewayRouter{run: fk.run}
	err := r.SetWeight(context.Background(), Change{
		Route: "web", Namespace: "prod",
		StableService: "web-stable", CanaryService: "web-canary", Weight: 30,
	})
	if err != nil {
		t.Fatalf("SetWeight: %v", err)
	}
	var ops []struct {
		Op    string
		Path  string
		Value json.RawMessage
	}
	if err := json.Unmarshal([]byte(fk.patchBody), &ops); err != nil {
		t.Fatalf("patch body not JSON: %v (%s)", err, fk.patchBody)
	}
	// stable ref index 0 → 70, canary ref index 1 → 30.
	want := map[string]int{
		"/spec/rules/0/backendRefs/0/weight": 70,
		"/spec/rules/0/backendRefs/1/weight": 30,
	}
	got := map[string]int{}
	if len(ops) != 3 || ops[0].Op != "test" || ops[0].Path != "/metadata/resourceVersion" || string(ops[0].Value) != `"123"` {
		t.Fatalf("patch must guard the observed revision before changing either weight: %s", fk.patchBody)
	}
	for _, o := range ops[1:] {
		if o.Op != "add" {
			t.Errorf("op = %q, want add", o.Op)
		}
		var weight int
		if err := json.Unmarshal(o.Value, &weight); err != nil {
			t.Fatal(err)
		}
		got[o.Path] = weight
	}
	for path, w := range want {
		if got[path] != w {
			t.Errorf("%s = %d, want %d (ops=%s)", path, got[path], w, fk.patchBody)
		}
	}
}

func TestGatewayRouter_SetWeight_NoMatchingBackend(t *testing.T) {
	fk := &fakeKubectl{routeJSON: `{"metadata":{"resourceVersion":"123"},"spec":{"rules":[{"backendRefs":[{"name":"other"}]}]}}`}
	r := &gatewayRouter{run: fk.run}
	err := r.SetWeight(context.Background(), Change{
		Route: "web", Namespace: "prod", StableService: "web-stable", CanaryService: "web-canary", Weight: 50,
	})
	if err == nil || !strings.Contains(err.Error(), "no stable and canary backend pair") {
		t.Fatalf("err = %v, want no-matching-backend error", err)
	}
	if fk.patchArgs != nil {
		t.Error("must not patch when no backendRef matches")
	}
}

func TestBuildRouter_GatewayProviderNoPlugin(t *testing.T) {
	r, err := BuildRouter(context.Background(), &config.TrafficRouting{Provider: "gateway", Route: "web", StableService: "s", CanaryService: "c"})
	if err != nil {
		t.Fatalf("BuildRouter(gateway): %v", err)
	}
	if _, ok := r.(*gatewayRouter); !ok {
		t.Errorf("want *gatewayRouter, got %T", r)
	}
}

func TestBuildRouter_UnknownProvider(t *testing.T) {
	if _, err := BuildRouter(context.Background(), &config.TrafficRouting{Provider: "nope"}); err == nil {
		t.Fatal("unknown provider must error")
	}
}

func TestGatewayRouter_SetWeight_RejectsUnsafeBackendLayout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, rules string
	}{
		{"missing canary", `[{"backendRefs":[{"name":"s"}]}]`},
		{"different rules", `[{"backendRefs":[{"name":"s"}]},{"backendRefs":[{"name":"c"}]}]`},
		{"duplicate stable", `[{"backendRefs":[{"name":"s","port":80},{"name":"s","port":81},{"name":"c"}]}]`},
		{"external namespace", `[{"backendRefs":[{"name":"s"},{"name":"c","namespace":"external"}]}]`},
		{"other kind", `[{"backendRefs":[{"name":"s"},{"name":"c","group":"acme.test","kind":"Store"}]}]`},
		{"third backend changes percentage", `[{"backendRefs":[{"name":"s"},{"name":"c"},{"name":"other"}]}]`},
		{"valid rule before incomplete rule", `[{"backendRefs":[{"name":"s"},{"name":"c"}]},{"backendRefs":[{"name":"s"}]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeKubectl{routeJSON: `{"metadata":{"resourceVersion":"123"},"spec":{"rules":` + tc.rules + `}}`}
			router := &gatewayRouter{run: fake.run}
			err := router.SetWeight(context.Background(), Change{Route: "web", Namespace: "prod", StableService: "s", CanaryService: "c", Weight: 30})
			if err == nil || fake.patchArgs != nil {
				t.Fatalf("unsafe route was accepted or patched: err=%v patch=%s", err, fake.patchBody)
			}
		})
	}
}

func TestGatewayRouter_SetWeight_PatchesAllMatchingPairs(t *testing.T) {
	t.Parallel()
	fake := &fakeKubectl{routeJSON: `{
	  "metadata":{"namespace":"prod","resourceVersion":"123"},
	  "spec":{"rules":[
	    {"backendRefs":[{"name":"unrelated"}]},
	    {"backendRefs":[{"name":"c","namespace":"prod","kind":"Service"},{"name":"s"}]},
	    {"backendRefs":[{"name":"s"},{"name":"c"}]}
	  ]}
	}`}
	router := &gatewayRouter{run: fake.run}
	err := router.SetWeight(context.Background(), Change{Route: "web", StableService: "s", CanaryService: "c", Weight: 30})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/spec/rules/1/backendRefs/0/weight", "/spec/rules/1/backendRefs/1/weight",
		"/spec/rules/2/backendRefs/0/weight", "/spec/rules/2/backendRefs/1/weight",
	} {
		if !strings.Contains(fake.patchBody, path) {
			t.Errorf("missing change to %s in %s", path, fake.patchBody)
		}
	}
	if strings.Contains(fake.patchBody, "/spec/rules/0/") {
		t.Errorf("unrelated rule was included in %s", fake.patchBody)
	}
}
