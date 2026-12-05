package trafficrouting

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"go.klarlabs.de/rollops/internal/domain/digest"
)

const (
	gatewayResource = "httproutes.gateway.networking.k8s.io"
	gatewayReceipt  = "rollops.klarlabs.de/exposure-receipt"
)

var (
	// ErrGatewayChanged means the reviewed route layout or exposure changed.
	ErrGatewayChanged = errors.New("trafficrouting: reviewed Gateway route changed")
	// ErrGatewayUnavailable reports an unconfirmed read or conditional write.
	ErrGatewayUnavailable = errors.New("trafficrouting: Gateway operation could not be confirmed")
)

// GatewayWeights preserves the exact relative weights for one backend pair.
type GatewayWeights struct {
	Stable int `json:"stable"`
	Canary int `json:"canary"`
}

// GatewayExposure identifies an observed HTTPRoute spec and its managed weights.
// The layout digest binds the route identity and the rest of the spec.
type GatewayExposure struct {
	Layout     string           `json:"layout"`
	Generation int64            `json:"generation"`
	Weights    []GatewayWeights `json:"weights"`
}

// Matches reports whether both observations identify the same route state.
func (s GatewayExposure) Matches(other GatewayExposure) bool {
	return s.Layout == other.Layout && s.Generation == other.Generation && slices.Equal(s.Weights, other.Weights)
}

// Valid reports whether an exposure can be used as a reviewed baseline.
func (s GatewayExposure) Valid() bool {
	_, err := digest.Parse(s.Layout)
	return err == nil && s.Generation > 0 && len(s.Weights) != 0 && validGatewayWeights(s.Weights)
}

func validGatewayWeights(weights []GatewayWeights) bool {
	for _, w := range weights {
		if w.Stable < 0 || w.Stable > 1_000_000 || w.Canary < 0 || w.Canary > 1_000_000 {
			return false
		}
	}
	return true
}

// ReviewedGateway manages a reviewed Gateway route and observes its workload.
type ReviewedGateway interface {
	InspectExposure(context.Context, Change) (GatewayExposure, error)
	ObserveReviewedExposure(context.Context, Change, GatewayExposure, []GatewayWeights, string) (GatewayExposure, error)
	InspectWorkload(context.Context, Change, string) (GatewayWorkloadObservation, error)
	SetReviewedExposure(context.Context, Change, GatewayExposure, []GatewayWeights, string) (GatewayExposure, error)
}

// NewReviewedGateway opens a Gateway route in the workload's Kubernetes
// context. Observations and conditional updates use that same context.
func NewReviewedGateway(kubeconfig, kubeContext string) ReviewedGateway {
	return newGatewayRouter(kubeconfig, kubeContext)
}

// NewReviewedGatewayWithRunner uses the same destination guard as the reviewed
// workload for observation and mutation of its route.
func NewReviewedGatewayWithRunner(run func(context.Context, []byte, ...string) (string, error)) ReviewedGateway {
	return &gatewayRouter{run: run}
}

func (r *gatewayRouter) InspectExposure(ctx context.Context, change Change) (GatewayExposure, error) {
	_, _, state, err := r.readExposure(ctx, change)
	return state, err
}

// ObserveReviewedExposure confirms either the original state or the exact
// receipt and state of an attempted update without changing the route.
func (r *gatewayRouter) ObserveReviewedExposure(ctx context.Context, change Change, expected GatewayExposure, weights []GatewayWeights, key string) (GatewayExposure, error) {
	want, receipt, err := gatewayIntent(expected, weights, key)
	if err != nil {
		return GatewayExposure{}, err
	}
	hr, _, observed, err := r.readExposure(ctx, change)
	if err != nil {
		return GatewayExposure{}, err
	}
	if _, err := matchGatewayIntent(hr, observed, expected, want, receipt); err != nil {
		return GatewayExposure{}, err
	}
	return observed, nil
}

// SetReviewedExposure commits weights and a retry receipt in one conditional
// patch. The receipt is accepted only with the resulting spec generation.
func (r *gatewayRouter) SetReviewedExposure(ctx context.Context, change Change, expected GatewayExposure, weights []GatewayWeights, key string) (GatewayExposure, error) {
	want, receipt, err := gatewayIntent(expected, weights, key)
	if err != nil {
		return GatewayExposure{}, err
	}
	hr, pairs, observed, err := r.readExposure(ctx, change)
	if err != nil {
		return GatewayExposure{}, err
	}
	done, err := matchGatewayIntent(hr, observed, expected, want, receipt)
	if err != nil {
		return GatewayExposure{}, err
	}
	if done {
		return observed, nil
	}
	ops := []patchOp{{Op: "test", Path: "/metadata/resourceVersion", Value: hr.Metadata.ResourceVersion}}
	for i, pair := range pairs {
		if pair.weights != weights[i] {
			ops = append(ops, pair.patch(weights[i])...)
		}
	}
	if hr.Metadata.Annotations == nil {
		hr.Metadata.Annotations = make(map[string]string)
	}
	hr.Metadata.Annotations[gatewayReceipt] = receipt
	ops = append(ops, patchOp{Op: "add", Path: "/metadata/annotations", Value: hr.Metadata.Annotations})
	body, err := json.Marshal(ops)
	if err != nil {
		return GatewayExposure{}, err
	}
	if _, err := r.run(ctx, nil, "patch", gatewayResource, change.Route, "-n", change.Namespace, "--type=json", "-p", string(body)); err != nil {
		return GatewayExposure{}, ErrGatewayUnavailable
	}
	updated, _, result, err := r.readExposure(ctx, change)
	if err != nil {
		return GatewayExposure{}, err
	}
	if updated.Metadata.Annotations[gatewayReceipt] != receipt || !result.Matches(want) {
		return GatewayExposure{}, ErrGatewayChanged
	}
	return result, nil
}

func gatewayIntent(expected GatewayExposure, weights []GatewayWeights, key string) (GatewayExposure, string, error) {
	if _, err := digest.Parse(key); err != nil || !expected.Valid() || len(weights) != len(expected.Weights) || !validGatewayWeights(weights) {
		return GatewayExposure{}, "", ErrGatewayChanged
	}
	want := GatewayExposure{Layout: expected.Layout, Generation: expected.Generation, Weights: weights}
	if !slices.Equal(expected.Weights, weights) {
		want.Generation++
	}
	return want, digest.Of(marshalGatewayIntent(expected, want, key)).String(), nil
}

func matchGatewayIntent(hr httpRoute, observed, expected, want GatewayExposure, receipt string) (bool, error) {
	if hr.Metadata.Annotations[gatewayReceipt] == receipt {
		if observed.Matches(want) {
			return true, nil
		}
		return false, ErrGatewayChanged
	}
	if !observed.Matches(expected) {
		return false, ErrGatewayChanged
	}
	return false, nil
}

func marshalGatewayIntent(expected, desired GatewayExposure, key string) []byte {
	// All fields have concrete scalar or slice types that JSON can encode.
	body, _ := json.Marshal(struct {
		Before GatewayExposure
		After  GatewayExposure
		Key    string
	}{expected, desired, key})
	return body
}

func (r *gatewayRouter) readExposure(ctx context.Context, change Change) (httpRoute, []gatewayPair, GatewayExposure, error) {
	raw, err := r.run(ctx, nil, "get", gatewayResource, change.Route, "-n", change.Namespace, "-o", "json")
	if err != nil {
		return httpRoute{}, nil, GatewayExposure{}, ErrGatewayUnavailable
	}
	var hr httpRoute
	if json.Unmarshal([]byte(raw), &hr) != nil || hr.Metadata.UID == "" || hr.Metadata.Generation < 1 ||
		hr.Metadata.ResourceVersion == "" || hr.Metadata.Namespace != change.Namespace {
		return httpRoute{}, nil, GatewayExposure{}, ErrGatewayChanged
	}
	pairs, err := gatewayPairs(hr, change)
	if err != nil {
		return httpRoute{}, nil, GatewayExposure{}, ErrGatewayChanged
	}
	state, err := gatewayExposure(hr, pairs)
	return hr, pairs, state, err
}

func gatewayExposure(hr httpRoute, pairs []gatewayPair) (GatewayExposure, error) {
	// Raw messages preserve integer precision and avoid exposing any routing
	// filters or headers. Kubernetes JSON supplies canonical nested objects.
	var spec map[string]json.RawMessage
	var rules []map[string]json.RawMessage
	if json.Unmarshal(hr.Spec, &spec) != nil || json.Unmarshal(spec["rules"], &rules) != nil {
		return GatewayExposure{}, ErrGatewayChanged
	}
	state := GatewayExposure{Generation: hr.Metadata.Generation, Weights: make([]GatewayWeights, 0, len(pairs))}
	for _, p := range pairs {
		var refs []map[string]json.RawMessage
		if json.Unmarshal(rules[p.rule]["backendRefs"], &refs) != nil {
			return GatewayExposure{}, ErrGatewayChanged
		}
		if !weightOnlyFilters(rules[p.rule]["filters"]) || !weightOnlyFilters(refs[p.stable]["filters"]) ||
			!weightOnlyFilters(refs[p.canary]["filters"]) {
			return GatewayExposure{}, ErrGatewayChanged
		}
		delete(refs[p.stable], "weight")
		delete(refs[p.canary], "weight")
		rules[p.rule]["backendRefs"], _ = json.Marshal(refs)
		state.Weights = append(state.Weights, p.weights)
	}
	spec["rules"], _ = json.Marshal(rules)
	body, err := json.Marshal(spec)
	if err != nil {
		return GatewayExposure{}, ErrGatewayChanged
	}
	state.Layout = digest.Of(append([]byte(hr.Metadata.UID+"\x00"), body...)).String()
	if !state.Valid() {
		return GatewayExposure{}, ErrGatewayChanged
	}
	return state, nil
}

// Filters that mirror, redirect, or delegate routing can bypass the weights.
func weightOnlyFilters(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var filters []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &filters) != nil {
		return false
	}
	for _, filter := range filters {
		switch filter.Type {
		case "RequestHeaderModifier", "ResponseHeaderModifier", "URLRewrite":
		default:
			return false
		}
	}
	return true
}
