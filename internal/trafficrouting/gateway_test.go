package trafficrouting

import (
	"encoding/json"
	"testing"
)

func TestGatewayPairsRejectsUnsafeBackendLayout(t *testing.T) {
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
			var route httpRoute
			if err := json.Unmarshal([]byte(`{"metadata":{"namespace":"prod"},"spec":{"rules":`+tc.rules+`}}`), &route); err != nil {
				t.Fatal(err)
			}
			if _, err := gatewayPairs(route, Change{Route: "web", Namespace: "prod", StableService: "s", CanaryService: "c"}); err == nil {
				t.Fatal("unsafe route was accepted")
			}
		})
	}
}

func TestGatewayPairsSelectsAllMatchingRules(t *testing.T) {
	t.Parallel()
	var route httpRoute
	if err := json.Unmarshal([]byte(`{
   "metadata":{"namespace":"prod"},
   "spec":{"rules":[
     {"backendRefs":[{"name":"unrelated"}]},
     {"backendRefs":[{"name":"c","namespace":"prod","kind":"Service","weight":5},{"name":"s","weight":20}]},
     {"backendRefs":[{"name":"s","weight":30},{"name":"c","weight":10}]}
   ]}
 }`), &route); err != nil {
		t.Fatal(err)
	}
	pairs, err := gatewayPairs(route, Change{Route: "web", Namespace: "prod", StableService: "s", CanaryService: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 2 || pairs[0] != (gatewayPair{rule: 1, stable: 1, canary: 0, weights: GatewayWeights{Stable: 20, Canary: 5}}) ||
		pairs[1] != (gatewayPair{rule: 2, stable: 0, canary: 1, weights: GatewayWeights{Stable: 30, Canary: 10}}) {
		t.Fatalf("unexpected backend pairs: %+v", pairs)
	}
}
