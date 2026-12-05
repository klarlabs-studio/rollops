package v1grpc_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"go.klarlabs.de/rollops/pkg/target/rollopstargetv1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	"go.klarlabs.de/rollops/pkg/target/v1grpc"
)

// fake is the far side of the wire. Every method answers from a field, so a
// test says what the plugin does without a mock framework.
type fake struct {
	caps targetv1.Capabilities

	inspect  targetv1.ObservedState
	plan     targetv1.PlanResult
	apply    targetv1.ApplyResult
	observe  targetv1.Observation
	drift    targetv1.DriftResult
	pruned   int
	lastReq  targetv1.ApplyRequest
	lastDrft targetv1.DriftRequest

	err error // returned by every method when non-nil
}

func (f *fake) Metadata() targetv1.Metadata {
	return targetv1.Metadata{Kind: "fake", Name: "x/test/one", Version: "9"}
}

func (f *fake) Capabilities(context.Context) (targetv1.Capabilities, error) {
	return f.caps, f.err
}

func (f *fake) Inspect(context.Context, targetv1.InspectRequest) (targetv1.ObservedState, error) {
	return f.inspect, f.err
}

func (f *fake) Plan(context.Context, targetv1.PlanRequest) (targetv1.PlanResult, error) {
	return f.plan, f.err
}

func (f *fake) Apply(_ context.Context, req targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	f.lastReq = req
	return f.apply, f.err
}

func (f *fake) Observe(context.Context, targetv1.ObserveRequest) (targetv1.Observation, error) {
	return f.observe, f.err
}

func (f *fake) Rollback(context.Context, targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	return targetv1.RollbackResult{Changed: true, Detail: "rolled back"}, f.err
}

func (f *fake) Promote(context.Context, targetv1.PromoteRequest) (targetv1.PromoteResult, error) {
	return targetv1.PromoteResult{Detail: "promoted"}, f.err
}

func (f *fake) DetectDrift(_ context.Context, req targetv1.DriftRequest) (targetv1.DriftResult, error) {
	f.lastDrft = req
	return f.drift, f.err
}

func (f *fake) Prune(context.Context, targetv1.PruneRequest) (targetv1.PruneResult, error) {
	f.pruned++
	return targetv1.PruneResult{Removed: 4}, f.err
}

// bare implements the mandatory contract and none of the optional
// subinterfaces, which is what a v1-era target looks like on the plugin side.
type bare struct{}

func (b *bare) Metadata() targetv1.Metadata { return targetv1.Metadata{Kind: "bare", Name: "x/b"} }

func (b *bare) Capabilities(context.Context) (targetv1.Capabilities, error) {
	return targetv1.Capabilities{}, nil
}

func (b *bare) Inspect(context.Context, targetv1.InspectRequest) (targetv1.ObservedState, error) {
	return targetv1.ObservedState{}, nil
}

func (b *bare) Plan(context.Context, targetv1.PlanRequest) (targetv1.PlanResult, error) {
	return targetv1.PlanResult{}, nil
}

func (b *bare) Apply(context.Context, targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	return targetv1.ApplyResult{}, nil
}

func (b *bare) Observe(context.Context, targetv1.ObserveRequest) (targetv1.Observation, error) {
	return targetv1.Observation{}, nil
}

func (b *bare) Rollback(context.Context, targetv1.RollbackRequest) (targetv1.RollbackResult, error) {
	return targetv1.RollbackResult{}, targetv1.Unsupported("Rollback", targetv1.CapabilityNativeRollback)
}

// rawFake serves the generated interface directly, for the cases where the
// point is what a plugin the host did not write puts on the wire.
type rawFake struct {
	rollopstargetv1.UnimplementedTargetServer
	caps []string
}

func (r *rawFake) GetCapabilities(context.Context, *rollopstargetv1.GetCapabilitiesRequest) (*rollopstargetv1.GetCapabilitiesResponse, error) {
	return &rollopstargetv1.GetCapabilitiesResponse{Capabilities: r.caps}, nil
}

// dial serves impl over an in-process connection and hands back the host-side
// view of it. Everything a test asserts therefore crossed a real wire.
func dial(t *testing.T, impl targetv1.Target) targetv1.Target {
	t.Helper()
	return dialRaw(t, func(g *grpc.Server) {
		rollopstargetv1.RegisterTargetServer(g, v1grpc.NewServer(impl))
	})
}

func dialRaw(t *testing.T, register func(*grpc.Server)) targetv1.Target {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	register(g)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return v1grpc.NewClient(rollopstargetv1.NewTargetClient(conn),
		targetv1.Metadata{Kind: "fake", Name: "x/test/one", Version: "9"})
}

func TestAnUnsupportedCapabilityStaysUnsupportedAcrossTheWire(t *testing.T) {
	// The whole point of making the optional methods mandatory on the wire:
	// "I cannot do this" has to arrive as itself, not as a generic failure the
	// caller reads as a broken plugin.
	c := dial(t, &bare{})

	_, err := c.(targetv1.Pruner).Prune(context.Background(), targetv1.PruneRequest{})

	if !targetv1.IsUnsupported(err) {
		t.Fatalf("Prune gave %v, want unsupported", err)
	}
	var te *targetv1.Error
	if !errors.As(err, &te) || te.Capability != targetv1.CapabilityPrune {
		t.Errorf("the error names capability %q, want %q", te.Capability, targetv1.CapabilityPrune)
	}
}

func TestEveryKindSurvivesTheWire(t *testing.T) {
	// A gRPC code is the only thing a status carries by default, and there are
	// fewer codes than kinds. A kind that arrives as something else is a caller
	// retrying what it should have refused, or refusing what it should retry.
	kinds := []targetv1.Kind{
		targetv1.KindUnsupported,
		targetv1.KindInvalid,
		targetv1.KindNotFound,
		targetv1.KindDenied,
		targetv1.KindConflict,
		targetv1.KindUnavailable,
		targetv1.KindTimeout,
		targetv1.KindCanceled,
		targetv1.KindInternal,
	}
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := dial(t, &fake{err: targetv1.Failf(kind, "Inspect", nil, "boom")})

			_, err := c.Inspect(context.Background(), targetv1.InspectRequest{})

			if got := targetv1.KindOf(err); got != kind {
				t.Errorf("kind %q arrived as %q", kind, got)
			}
		})
	}
}

func TestAnIdempotencyConflictKeepsItsKey(t *testing.T) {
	// Without the key the host cannot say which operation it double-sent, and
	// the conflict is unactionable.
	c := dial(t, &fake{err: targetv1.IdempotencyConflict("Apply", "dep-1/op-1")})

	_, err := c.Apply(context.Background(), targetv1.ApplyRequest{
		Desired: targetv1.DesiredState{Checksum: "abc"}, IdempotencyKey: "dep-1/op-1",
	})

	var te *targetv1.Error
	if !errors.As(err, &te) {
		t.Fatalf("Apply gave %v, want a target error", err)
	}
	if te.Kind != targetv1.KindConflict || te.IdempotencyKey != "dep-1/op-1" {
		t.Errorf("the conflict arrived as %+v", te)
	}
}

func TestAPlainFailureFromAnOlderPluginStillHasAKind(t *testing.T) {
	// A plugin that attaches no detail is not a plugin whose errors are
	// kindless: the code alone is enough to place it.
	c := dialRaw(t, func(g *grpc.Server) {
		rollopstargetv1.RegisterTargetServer(g, &rawFake{})
	})

	_, err := c.Inspect(context.Background(), targetv1.InspectRequest{})

	if got := targetv1.KindOf(err); got != targetv1.KindUnsupported {
		t.Errorf("an unimplemented method gave kind %q, want %q", got, targetv1.KindUnsupported)
	}
}

func TestACapabilityNameTheHostDoesNotKnowIsIgnored(t *testing.T) {
	// A plugin may gain a capability in a patch release. Refusing the whole
	// answer because one name is new would break every host older than it.
	c := dialRaw(t, func(g *grpc.Server) {
		rollopstargetv1.RegisterTargetServer(g, &rawFake{caps: []string{"drift", "time-travel"}})
	})

	caps, err := c.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if caps != (targetv1.Capabilities{DriftDetection: true}) {
		t.Errorf("capabilities are %+v, want drift alone", caps)
	}
}

func TestCapabilitiesCrossAsNames(t *testing.T) {
	c := dial(t, &fake{caps: targetv1.Capabilities{DriftDetection: true, Prune: true}})

	caps, err := c.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if caps != (targetv1.Capabilities{DriftDetection: true, Prune: true}) {
		t.Errorf("capabilities are %+v, want drift and prune", caps)
	}
}

func TestTheDesiredStateArrivesByteForByte(t *testing.T) {
	// Spec is opaque to everything but the target that declared Kind. A wire
	// that reinterprets it has made the host care about the substrate.
	f := &fake{}
	c := dial(t, f)
	spec := []byte{0x00, 0xff, 0x7f, 'a'}

	if _, err := c.Apply(context.Background(), targetv1.ApplyRequest{
		Desired: targetv1.DesiredState{
			Kind:     "kubernetes",
			Spec:     spec,
			Checksum: "sha256:abc",
			Labels:   map[string]string{"env": "prod"},
			Rendered: []byte("kind: Deployment\n"),
		},
		IdempotencyKey: "dep-1/op-1",
	}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got := f.lastReq
	if string(got.Desired.Spec) != string(spec) {
		t.Errorf("spec arrived as %v", got.Desired.Spec)
	}
	if got.Desired.Kind != "kubernetes" || got.Desired.Checksum != "sha256:abc" {
		t.Errorf("desired state arrived as %+v", got.Desired)
	}
	if got.Desired.Labels["env"] != "prod" {
		t.Errorf("labels arrived as %v", got.Desired.Labels)
	}
	// A pointer spec's resolved bytes are what a rollback restores; a wire that
	// drops them makes the plugin resolve the pointer again, against a source
	// that may have moved on.
	if string(got.Desired.Rendered) != "kind: Deployment\n" {
		t.Errorf("rendered bytes arrived as %q", got.Desired.Rendered)
	}
	if got.IdempotencyKey != "dep-1/op-1" {
		t.Errorf("idempotency key arrived as %q", got.IdempotencyKey)
	}
}

func TestAPlanCrossesWithItsBlockers(t *testing.T) {
	c := dial(t, &fake{plan: targetv1.PlanResult{
		Changes:          true,
		Diff:             "- replicas: 3",
		Rendered:         []byte("rendered"),
		Blockers:         []string{"rbac: cannot create middlewares"},
		RenderedChecksum: "sha:over-the-rendered-bytes",
	}})

	res, err := c.Plan(context.Background(), targetv1.PlanRequest{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !res.Changes || res.Diff != "- replicas: 3" || string(res.Rendered) != "rendered" {
		t.Errorf("plan arrived as %+v", res)
	}
	if len(res.Blockers) != 1 {
		t.Fatalf("blockers arrived as %v", res.Blockers)
	}
	// Losing this in transit would silently restore the bug it exists to fix:
	// the host would key drift on the pointer's checksum again.
	if res.RenderedChecksum != "sha:over-the-rendered-bytes" {
		t.Errorf("rendered checksum arrived as %q", res.RenderedChecksum)
	}
}

func TestTheInventoryCrossesWithItsOwnershipTree(t *testing.T) {
	c := dial(t, &fake{inspect: targetv1.ObservedState{
		Fingerprint: "abc",
		Resources: []targetv1.Resource{
			{Kind: "Deployment", Name: "api", Namespace: "prod", Status: "ready"},
			{Kind: "Pod", Name: "api-1", Namespace: "prod", Status: "ready", Parent: "api"},
		},
		Meta: map[string]string{"revision": "7"},
	}})

	state, err := c.Inspect(context.Background(), targetv1.InspectRequest{})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if state.Fingerprint != "abc" || len(state.Resources) != 2 {
		t.Fatalf("state arrived as %+v", state)
	}
	if state.Resources[1].Parent != "api" {
		t.Errorf("the ownership link was lost: %+v", state.Resources[1])
	}
	if state.Meta["revision"] != "7" {
		t.Errorf("meta arrived as %v", state.Meta)
	}
}

func TestHealthCrossesAsAVerdictNotAString(t *testing.T) {
	c := dial(t, &fake{observe: targetv1.Observation{
		Fingerprint: "abc",
		Health:      targetv1.HealthStatus{State: targetv1.HealthDegraded, Reason: "1/3 ready"},
	}})

	obs, err := c.Observe(context.Background(), targetv1.ObserveRequest{Handle: "h1"})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.Health.State != targetv1.HealthDegraded || obs.Health.Reason != "1/3 ready" {
		t.Errorf("health arrived as %+v", obs.Health)
	}
}

func TestTheOptionalMethodsReachTheTarget(t *testing.T) {
	f := &fake{drift: targetv1.DriftResult{Drifted: true, Detail: "replicas 3 -> 5"}}
	c := dial(t, f)
	ctx := context.Background()

	drift, err := c.(targetv1.Drifter).DetectDrift(ctx, targetv1.DriftRequest{
		Desired: targetv1.DesiredState{Checksum: "abc"},
	})
	if err != nil {
		t.Fatalf("DetectDrift: %v", err)
	}
	if !drift.Drifted || f.lastDrft.Desired.Checksum != "abc" {
		t.Errorf("drift arrived as %+v from request %+v", drift, f.lastDrft)
	}

	pruned, err := c.(targetv1.Pruner).Prune(ctx, targetv1.PruneRequest{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pruned.Removed != 4 || f.pruned != 1 {
		t.Errorf("prune removed %d over %d calls", pruned.Removed, f.pruned)
	}

	promoted, err := c.(targetv1.Promoter).Promote(ctx, targetv1.PromoteRequest{Handle: "h1"})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if promoted.Detail != "promoted" {
		t.Errorf("promote arrived as %+v", promoted)
	}

	back, err := c.Rollback(ctx, targetv1.RollbackRequest{Handle: "h1"})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !back.Changed || back.Detail != "rolled back" {
		t.Errorf("rollback arrived as %+v", back)
	}
}

func TestTheClientMetadataIsTheHostsNotTheWires(t *testing.T) {
	// Metadata is local by design: no call, nothing that can fail. The host
	// names the bound instance, because a plugin does not know how it was
	// named in configuration.
	c := dial(t, &fake{})

	if got := c.Metadata().Name; got != "x/test/one" {
		t.Errorf("metadata name is %q, want the host's", got)
	}
}

func TestACancelledCallIsNotReportedAsBroken(t *testing.T) {
	c := dial(t, &fake{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Inspect(ctx, targetv1.InspectRequest{})

	if got := targetv1.KindOf(err); got != targetv1.KindCanceled {
		t.Errorf("a cancelled call gave kind %q, want %q", got, targetv1.KindCanceled)
	}
}

func TestTheClientSatisfiesTheWholeContract(t *testing.T) {
	c := dial(t, &fake{})
	if _, ok := c.(targetv1.Drifter); !ok {
		t.Errorf("the client cannot drift, so a capability check could be skipped by assertion")
	}
	if _, ok := c.(targetv1.Pruner); !ok {
		t.Errorf("the client cannot prune")
	}
	if _, ok := c.(targetv1.Promoter); !ok {
		t.Errorf("the client cannot promote")
	}
}

func TestApplyRequiresKeyAtBothWireBoundaries(t *testing.T) {
	client := dial(t, &bare{})
	_, err := client.Apply(t.Context(), targetv1.ApplyRequest{})
	if targetv1.KindOf(err) != targetv1.KindInvalid {
		t.Fatalf("client Apply: got %v, want invalid", err)
	}

	server := v1grpc.NewServer(&bare{})
	_, err = server.Apply(t.Context(), &rollopstargetv1.ApplyRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("server Apply: got %v, want invalid argument", err)
	}
}

func TestUntypedProviderErrorKeepsPrivateCauseOffTheWire(t *testing.T) {
	client := dial(t, &fake{err: errors.New("private-value")})
	_, err := client.Inspect(t.Context(), targetv1.InspectRequest{})
	if targetv1.KindOf(err) != targetv1.KindInternal || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("Inspect: want safe internal error, got %v", err)
	}
}

type blockingApply struct {
	bare
	started chan struct{}
	stopped chan struct{}
}

func (b *blockingApply) Apply(ctx context.Context, _ targetv1.ApplyRequest) (targetv1.ApplyResult, error) {
	close(b.started)
	<-ctx.Done()
	close(b.stopped)
	return targetv1.ApplyResult{}, ctx.Err()
}

func TestCancellationReachesAnInFlightProvider(t *testing.T) {
	provider := &blockingApply{started: make(chan struct{}), stopped: make(chan struct{})}
	client := dial(t, provider)
	budget, finish := context.WithTimeout(t.Context(), 5*time.Second)
	defer finish()
	ctx, cancel := context.WithCancel(budget)
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		_, err := client.Apply(ctx, targetv1.ApplyRequest{IdempotencyKey: "dep/op"})
		returned <- err
	}()
	select {
	case <-provider.started:
	case <-budget.Done():
		t.Fatal("provider never started")
	}
	cancel()
	select {
	case err := <-returned:
		if targetv1.KindOf(err) != targetv1.KindCanceled {
			t.Fatalf("Apply: got %v, want canceled", err)
		}
	case <-budget.Done():
		t.Fatal("caller did not return after cancellation")
	}
	select {
	case <-provider.stopped:
	case <-budget.Done():
		t.Fatal("cancellation did not reach provider")
	}
}

type scopeCheckingTarget struct{ bare }

func (*scopeCheckingTarget) Inspect(_ context.Context, req targetv1.InspectRequest) (targetv1.ObservedState, error) {
	if !req.FingerprintOnly {
		return targetv1.ObservedState{}, targetv1.Failf(targetv1.KindInvalid, "Inspect", nil, "expected fingerprint only")
	}
	return targetv1.ObservedState{}, nil
}

func (*scopeCheckingTarget) Plan(_ context.Context, req targetv1.PlanRequest) (targetv1.PlanResult, error) {
	if req.Mode != targetv1.PlanPreflight {
		return targetv1.PlanResult{}, targetv1.Failf(targetv1.KindInvalid, "Plan", nil, "expected preflight")
	}
	return targetv1.PlanResult{}, nil
}

func (*scopeCheckingTarget) Observe(_ context.Context, req targetv1.ObserveRequest) (targetv1.Observation, error) {
	if !req.HealthOnly {
		return targetv1.Observation{}, targetv1.Failf(targetv1.KindInvalid, "Observe", nil, "expected health only")
	}
	return targetv1.Observation{}, nil
}

func TestRequestScopesCrossTheWire(t *testing.T) {
	client := dial(t, &scopeCheckingTarget{})
	if _, err := client.Inspect(t.Context(), targetv1.InspectRequest{FingerprintOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Plan(t.Context(), targetv1.PlanRequest{Mode: targetv1.PlanPreflight}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Observe(t.Context(), targetv1.ObserveRequest{HealthOnly: true}); err != nil {
		t.Fatal(err)
	}
}
