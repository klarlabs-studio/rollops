package trafficrouting

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/digest"
)

func TestReviewedGatewayIgnoresStatusAndReplaysAtomicExposure(t *testing.T) {
	const original = `{
	  "metadata":{"namespace":"prod","uid":"route-uid","generation":7,"resourceVersion":"123"},
	  "spec":{"rules":[{"backendRefs":[{"name":"web-stable","weight":80},{"name":"web-canary","weight":5}]}]},
	  "status":{"current":true}
	}`
	raw := original
	writes := 0
	r := &gatewayRouter{run: func(_ context.Context, _ []byte, args ...string) (string, error) {
		if args[0] == "get" {
			return raw, nil
		}
		writes++
		var ops []patchOp
		if err := json.Unmarshal([]byte(args[len(args)-1]), &ops); err != nil {
			t.Fatal(err)
		}
		if len(ops) != 4 || ops[0].Op != "test" || ops[0].Value != "124" || ops[3].Path != "/metadata/annotations" {
			t.Fatalf("weight changes and receipt must share the fresh conditional patch: %+v", ops)
		}
		annotations, err := json.Marshal(ops[3].Value)
		if err != nil {
			t.Fatal(err)
		}
		raw = strings.ReplaceAll(original, `"generation":7,"resourceVersion":"123"`, `"generation":8,"resourceVersion":"125","annotations":`+string(annotations))
		raw = strings.ReplaceAll(raw, `"weight":80`, `"weight":70`)
		raw = strings.ReplaceAll(raw, `"weight":5`, `"weight":30`)
		return "", errors.New("simulated lost patch response")
	}}
	ctx := t.Context()
	change := Change{Route: "web", Namespace: "prod", StableService: "web-stable", CanaryService: "web-canary"}
	base, err := r.InspectExposure(ctx, change)
	if err != nil || len(base.Weights) != 1 || base.Weights[0] != (GatewayWeights{Stable: 80, Canary: 5}) || writes != 0 {
		t.Fatalf("read-only baseline = %+v, writes=%d, error=%v", base, writes, err)
	}

	raw = strings.ReplaceAll(original, `"resourceVersion":"123"`, `"resourceVersion":"124"`)
	key := digest.Of([]byte("deploy-a/step-2")).String()
	weights := []GatewayWeights{{Stable: 70, Canary: 30}}
	_, err = r.SetReviewedExposure(ctx, change, base, weights, key)
	if !errors.Is(err, ErrGatewayUnavailable) {
		t.Fatalf("lost response = %v", err)
	}
	observed, err := r.ObserveReviewedExposure(ctx, change, base, weights, key)
	if err != nil || len(observed.Weights) != 1 || observed.Weights[0] != weights[0] || writes != 1 {
		t.Fatalf("read-only confirmation = %+v, writes=%d, error=%v", observed, writes, err)
	}
	if _, err := r.ObserveReviewedExposure(ctx, change, base, weights, digest.Of([]byte("another operation")).String()); !errors.Is(err, ErrGatewayChanged) || writes != 1 {
		t.Fatalf("unrelated update with identical weights = %v, writes=%d", err, writes)
	}
	result, err := r.SetReviewedExposure(ctx, change, base, weights, key)
	if err != nil || len(result.Weights) != 1 || result.Weights[0] != weights[0] || writes != 1 {
		t.Fatalf("patch replay = %+v, writes=%d, error=%v", result, writes, err)
	}

	raw = strings.ReplaceAll(raw, `"generation":8`, `"generation":10`)
	if _, err := r.SetReviewedExposure(ctx, change, base, weights, key); !errors.Is(err, ErrGatewayChanged) || writes != 1 {
		t.Fatalf("external edit with retained receipt = %v, writes=%d", err, writes)
	}
}

func TestReviewedGatewayRejectsParallelExposureFromBackendFilters(t *testing.T) {
	const original = `{
	  "metadata":{"namespace":"prod","uid":"route-uid","generation":7,"resourceVersion":"123"},
	  "spec":{"rules":[{"filters":[{"type":"RequestMirror","requestMirror":{"backendRef":{"name":"web-canary","port":80}}}],
	    "backendRefs":[{"name":"web-stable","weight":80},{"name":"web-canary","weight":0}]}]}
	}`
	r := &gatewayRouter{run: func(_ context.Context, _ []byte, args ...string) (string, error) {
		if args[0] != "get" {
			t.Fatalf("read-only observation attempted a write: %v", args)
		}
		return original, nil
	}}
	change := Change{Route: "web", Namespace: "prod", StableService: "web-stable", CanaryService: "web-canary"}
	if _, err := r.InspectExposure(t.Context(), change); !errors.Is(err, ErrGatewayChanged) {
		t.Fatalf("route advertising zero exposure while mirroring requests was accepted: %v", err)
	}
}
