package trafficrouting

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// gatewayRouter is the built-in Gateway API router: it shifts canary weight by
// patching an HTTPRoute's backendRefs — the canary service to weight%, the
// stable service to (100-weight)% — via kubectl. Built-in so progressive
// delivery works without a plugin. Gateway API is the vendor-neutral standard;
// implementations (Istio, Contour, NGINX Gateway Fabric, …) honour the weights.
type gatewayRouter struct {
	kubeconfig string
	context    string
	// run is the kubectl exec seam; tests inject a fake.
	run func(ctx context.Context, stdin []byte, args ...string) (string, error)
}

func newGatewayRouter(kubeconfig, kubeContext string) *gatewayRouter {
	r := &gatewayRouter{kubeconfig: kubeconfig, context: kubeContext}
	r.run = r.kubectl
	return r
}

func (r *gatewayRouter) baseArgs() []string {
	var args []string
	if r.kubeconfig != "" {
		args = append(args, "--kubeconfig", r.kubeconfig)
	}
	if r.context != "" {
		args = append(args, "--context", r.context)
	}
	return args
}

func (r *gatewayRouter) kubectl(ctx context.Context, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append(r.baseArgs(), args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// httpRoute is the minimal shape we read to locate weighted backendRefs.
type httpRoute struct {
	Metadata struct {
		Namespace       string            `json:"namespace"`
		ResourceVersion string            `json:"resourceVersion"`
		UID             string            `json:"uid"`
		Generation      int64             `json:"generation"`
		Annotations     map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec json.RawMessage `json:"spec"`
}

type httpBackendRef struct {
	Name      string `json:"name"`
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Weight    *int   `json:"weight"`
}

func (r httpBackendRef) localService(namespace string) bool {
	return r.Group == "" && (r.Kind == "" || r.Kind == "Service") &&
		(r.Namespace == "" || r.Namespace == namespace)
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// SetWeight shifts traffic in rules that route exclusively to the configured
// stable and canary Services. A revision test keeps offsets and weights tied to
// the exact object that was read.
func (r *gatewayRouter) SetWeight(ctx context.Context, c Change) error {
	raw, err := r.run(ctx, nil, "get", "httproute", c.Route, "-n", c.Namespace, "-o", "json")
	if err != nil {
		return fmt.Errorf("trafficrouting: gateway: get httproute: %w", err)
	}
	var hr httpRoute
	if err := json.Unmarshal([]byte(raw), &hr); err != nil {
		return fmt.Errorf("trafficrouting: gateway: parse httproute: %w", err)
	}
	if hr.Metadata.ResourceVersion == "" {
		return fmt.Errorf("trafficrouting: gateway: httproute has no resource version")
	}
	pairs, err := gatewayPairs(hr, c)
	if err != nil {
		return err
	}
	ops := []patchOp{{Op: "test", Path: "/metadata/resourceVersion", Value: hr.Metadata.ResourceVersion}}
	for _, pair := range pairs {
		ops = append(ops, pair.patch(GatewayWeights{Stable: 100 - c.Weight, Canary: c.Weight})...)
	}
	body, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	if _, err := r.run(ctx, nil, "patch", "httproute", c.Route, "-n", c.Namespace, "--type=json", "-p", string(body)); err != nil {
		return fmt.Errorf("trafficrouting: gateway: patch weights: %w", err)
	}
	return nil
}

type gatewayPair struct {
	rule, stable, canary int
	weights              GatewayWeights
}

func (p gatewayPair) patch(weights GatewayWeights) []patchOp {
	return []patchOp{
		{Op: "add", Path: fmt.Sprintf("/spec/rules/%d/backendRefs/%d/weight", p.rule, p.stable), Value: weights.Stable},
		{Op: "add", Path: fmt.Sprintf("/spec/rules/%d/backendRefs/%d/weight", p.rule, p.canary), Value: weights.Canary},
	}
}

func gatewayPairs(hr httpRoute, c Change) ([]gatewayPair, error) {
	if c.StableService == "" || c.CanaryService == "" || c.StableService == c.CanaryService {
		return nil, fmt.Errorf("trafficrouting: gateway: distinct stable and canary Services are required")
	}
	var spec struct {
		Rules []struct {
			BackendRefs []httpBackendRef `json:"backendRefs"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(hr.Spec, &spec); err != nil {
		return nil, fmt.Errorf("trafficrouting: gateway: parse rules: %w", err)
	}
	namespace := hr.Metadata.Namespace
	if namespace == "" {
		namespace = c.Namespace
	}
	var pairs []gatewayPair
	for ri, rule := range spec.Rules {
		stable, canary := -1, -1
		for bi, ref := range rule.BackendRefs {
			switch ref.Name {
			case c.StableService:
				stable = bi
			case c.CanaryService:
				canary = bi
			}
		}
		if stable < 0 && canary < 0 {
			continue
		}
		if len(rule.BackendRefs) != 2 || stable < 0 || canary < 0 ||
			!rule.BackendRefs[stable].localService(namespace) || !rule.BackendRefs[canary].localService(namespace) {
			return nil, fmt.Errorf("trafficrouting: gateway: httproute rule %d must reference exactly the configured stable and canary Services in the route namespace", ri)
		}
		pairs = append(pairs, gatewayPair{rule: ri, stable: stable, canary: canary, weights: GatewayWeights{
			Stable: backendWeight(rule.BackendRefs[stable]), Canary: backendWeight(rule.BackendRefs[canary]),
		}})
	}
	if len(pairs) == 0 {
		return nil, fmt.Errorf("trafficrouting: gateway: httproute %s/%s has no stable and canary backend pair", namespace, c.Route)
	}
	return pairs, nil
}

func backendWeight(ref httpBackendRef) int {
	if ref.Weight == nil {
		return 1
	}
	return *ref.Weight
}
