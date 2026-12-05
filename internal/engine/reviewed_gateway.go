package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
	"go.klarlabs.de/rollops/internal/trafficrouting"
	verifyv1 "go.klarlabs.de/rollops/pkg/verify/v1"
)

// WithReviewedGatewayBuilder supplies a Gateway API implementation for the engine.
func WithReviewedGatewayBuilder(build func() trafficrouting.ReviewedGateway) Option {
	return func(e *Engine) { e.reviewedGatewayBuild = build }
}

// GatewayReview pins traffic intent and its read-only baseline to a deployment.
type GatewayReview struct {
	Control      deployment.GatewayTraffic      `json:"control"`
	Namespace    string                         `json:"namespace"`
	Workload     string                         `json:"workload"`
	Cluster      string                         `json:"cluster,omitempty"`
	NamespaceUID string                         `json:"namespaceUID,omitempty"`
	Topology     string                         `json:"topology"`
	Baseline     trafficrouting.GatewayExposure `json:"baseline"`
}

func (r GatewayReview) change() trafficrouting.Change {
	return trafficrouting.Change{Route: r.Control.Route, Namespace: r.Namespace, StableService: r.Control.StableService,
		CanaryService: r.Control.CanaryService}
}

func (r GatewayReview) matches(other GatewayReview) bool {
	return r.Control == other.Control && r.Namespace == other.Namespace && r.Workload == other.Workload &&
		r.Cluster == other.Cluster && r.NamespaceUID == other.NamespaceUID && r.Topology == other.Topology && r.Baseline.Matches(other.Baseline)
}

// ReviewGateway observes a stable-only route and confirms that the new image
// will keep the canary Deployment selectors and pod labels intact.
func (e *Engine) ReviewGateway(ctx context.Context, target config.Target, control deployment.GatewayTraffic) (GatewayReview, error) {
	namespace, _ := target.Spec["namespace"].(string)
	resource, _ := target.Spec["resource"].(string)
	manifest, _ := target.Spec["manifest"].(string)
	workload, deploymentResource := strings.CutPrefix(resource, "deployment/")
	if !deploymentResource || target.Kind != "kubernetes" || namespace == "" || workload == "" || control.Validate() != nil {
		return GatewayReview{}, trafficrouting.ErrGatewayChanged
	}
	shape, err := trafficrouting.GatewayManifestWorkload(manifest)
	if err != nil {
		return GatewayReview{}, err
	}
	review := GatewayReview{Control: control, Namespace: namespace, Workload: workload}
	review.Cluster, _ = target.Spec["cluster"].(string)
	review.NamespaceUID, _ = target.Spec["clusterNamespaceUID"].(string)
	gateway, err := e.reviewedGatewayClient(review)
	if err != nil {
		return GatewayReview{}, err
	}
	topology, err := gateway.InspectWorkload(ctx, review.change(), workload)
	if err != nil {
		return GatewayReview{}, err
	}
	if topology.Workload != shape {
		return GatewayReview{}, trafficrouting.ErrGatewayChanged
	}
	review.Topology = topology.Topology
	review.Baseline, err = gateway.InspectExposure(ctx, review.change())
	if err != nil {
		return GatewayReview{}, err
	}
	for _, weights := range review.Baseline.Weights {
		if weights.Stable == 0 || weights.Canary != 0 {
			return GatewayReview{}, trafficrouting.ErrGatewayChanged
		}
	}
	return review, nil
}

// SameGatewayWorkload reports whether both inline manifests preserve the
// selectors and pod labels required by the reviewed Gateway binding.
func SameGatewayWorkload(current, prior rollout.Manifest) bool {
	before, err := gatewayWorkloadFromTarget(prior)
	if err != nil {
		return false
	}
	after, err := gatewayWorkloadFromTarget(current)
	return err == nil && before == after
}

func gatewayWorkloadFromTarget(target rollout.Manifest) (string, error) {
	var spec struct {
		Manifest string `json:"manifest"`
	}
	if target.Kind != "kubernetes" || json.Unmarshal(target.Spec, &spec) != nil {
		return "", trafficrouting.ErrGatewayChanged
	}
	return trafficrouting.GatewayManifestWorkload(spec.Manifest)
}

type gatewayUpdate struct {
	Key     string                          `json:"key"`
	Weights []trafficrouting.GatewayWeights `json:"weights"`
}

type reviewedGatewayProgress struct {
	Review  GatewayReview                  `json:"review"`
	Current trafficrouting.GatewayExposure `json:"current"`
	Pending *gatewayUpdate                 `json:"pending,omitempty"`
	LastKey string                         `json:"lastKey,omitempty"`
}

func loadReviewedGateway(r rollout.Rollout) (*reviewedGatewayProgress, error) {
	if _, err := identity.ParsePlanID(r.ID); err != nil || len(r.DeliveryTraffic) == 0 {
		return nil, nil
	}
	var p reviewedGatewayProgress
	if json.Unmarshal(r.DeliveryTraffic, &p) != nil || p.Review.Control.Validate() != nil ||
		!p.Review.Baseline.Valid() || !p.Current.Valid() || p.Review.Workload == "" || p.Review.Namespace == "" ||
		(p.Review.Cluster == "") != (p.Review.NamespaceUID == "") {
		return nil, ErrDeploymentState
	}
	return &p, nil
}

func (e *Engine) saveReviewedGateway(ctx context.Context, r *rollout.Rollout, p *reviewedGatewayProgress) error {
	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}
	checkpoint := *r
	checkpoint.DeliveryTraffic = bytes
	checkpoint.UpdatedAt = e.now()
	if err := e.store.SaveRollout(ctx, checkpoint); err != nil {
		return err
	}
	*r = checkpoint
	return nil
}

func reviewedGatewayKey(rolloutID, stage string) string {
	return digest.Of([]byte("gateway\x00" + rolloutID + "\x00" + stage)).String()
}

func gatewayOperationError(err error) error {
	if errors.Is(err, trafficrouting.ErrGatewayChanged) {
		return errors.Join(ErrDeploymentState, err)
	}
	return errors.Join(ErrTargetUnavailable, err)
}

func checkGatewayTopology(ctx context.Context, gateway trafficrouting.ReviewedGateway, review GatewayReview) error {
	topology, err := gateway.InspectWorkload(ctx, review.change(), review.Workload)
	if err != nil {
		return gatewayOperationError(err)
	}
	if topology.Topology != review.Topology {
		return gatewayOperationError(trafficrouting.ErrGatewayChanged)
	}
	return nil
}

func checkGatewayExposure(ctx context.Context, gateway trafficrouting.ReviewedGateway, review GatewayReview, expected trafficrouting.GatewayExposure) error {
	actual, err := gateway.InspectExposure(ctx, review.change())
	if err != nil {
		return gatewayOperationError(err)
	}
	if !actual.Matches(expected) {
		return gatewayOperationError(trafficrouting.ErrGatewayChanged)
	}
	return checkGatewayTopology(ctx, gateway, review)
}

func (e *Engine) reviewedGatewayClient(review GatewayReview) (trafficrouting.ReviewedGateway, error) {
	if review.Cluster == "" && review.NamespaceUID == "" {
		return e.reviewedGatewayBuild(), nil
	}
	run, err := kubernetes.ReviewedClusterRunner(review.Cluster, review.Namespace, review.NamespaceUID)
	if err != nil {
		return nil, gatewayOperationError(trafficrouting.ErrGatewayUnavailable)
	}
	return trafficrouting.NewReviewedGatewayWithRunner(run), nil
}

func (e *Engine) checkReviewedGateway(ctx context.Context, p *reviewedGatewayProgress) error {
	if p.Pending != nil {
		return gatewayOperationError(trafficrouting.ErrGatewayUnavailable)
	}
	gateway, err := e.reviewedGatewayClient(p.Review)
	if err != nil {
		return err
	}
	return checkGatewayExposure(ctx, gateway, p.Review, p.Current)
}

func (e *Engine) observeGatewayPromotion(ctx context.Context, rolloutID string, p *reviewedGatewayProgress) (trafficrouting.GatewayExposure, error) {
	if p.Pending == nil || p.Pending.Key != reviewedGatewayKey(rolloutID, "promote") {
		return trafficrouting.GatewayExposure{}, ErrDeploymentState
	}
	gateway, err := e.reviewedGatewayClient(p.Review)
	if err != nil {
		return trafficrouting.GatewayExposure{}, err
	}
	if err := checkGatewayTopology(ctx, gateway, p.Review); err != nil {
		return trafficrouting.GatewayExposure{}, err
	}
	result, err := gateway.ObserveReviewedExposure(ctx, p.Review.change(), p.Current, p.Pending.Weights, p.Pending.Key)
	if err != nil {
		return trafficrouting.GatewayExposure{}, gatewayOperationError(err)
	}
	return result, nil
}

func (e *Engine) promoteReviewedGateway(ctx context.Context, r *rollout.Rollout, actor rollout.Identity) error {
	if _, err := identity.ParsePlanID(r.ID); err != nil || r.Strategy != rollout.StrategyBlueGreen {
		return nil
	}
	p, err := loadReviewedGateway(*r)
	if err != nil {
		return err
	}
	if p == nil {
		return ErrDeploymentState
	}
	weights := make([]trafficrouting.GatewayWeights, len(p.Current.Weights))
	for i := range weights {
		weights[i] = trafficrouting.GatewayWeights{Canary: 100}
	}
	return e.setReviewedGateway(ctx, r, p, "promote", weights, audit.ActionPromote, actor)
}

func (e *Engine) setReviewedGateway(ctx context.Context, r *rollout.Rollout, p *reviewedGatewayProgress, stage string,
	weights []trafficrouting.GatewayWeights, action audit.Action, actor rollout.Identity) error {
	key := reviewedGatewayKey(r.ID, stage)
	if p.Pending != nil && p.Pending.Key != key {
		return ErrDeploymentState
	}
	if p.LastKey == key {
		return e.checkReviewedGateway(ctx, p)
	}
	gateway, err := e.reviewedGatewayClient(p.Review)
	if err != nil {
		return err
	}
	if err := checkGatewayTopology(ctx, gateway, p.Review); err != nil {
		return err
	}
	if p.Pending == nil {
		p.Pending = &gatewayUpdate{Key: key, Weights: weights}
		if err := e.saveReviewedGateway(ctx, r, p); err != nil {
			return err
		}
	}
	result, err := gateway.SetReviewedExposure(ctx, p.Review.change(), p.Current, p.Pending.Weights, key)
	if err != nil {
		return gatewayOperationError(err)
	}
	if err := checkGatewayExposure(ctx, gateway, p.Review, result); err != nil {
		return err
	}
	p.Current, p.Pending, p.LastKey = result, nil, key
	if err := e.saveReviewedGateway(ctx, r, p); err != nil {
		return err
	}
	e.record(audit.Entry{Action: action, RolloutID: r.ID, TargetRef: r.TargetRef, Phase: string(r.Phase), Actor: actor,
		Detail: "reviewed Gateway exposure confirmed"})
	return nil
}

func (e *Engine) reviewedGatewayCheck(rolloutID string, p *reviewedGatewayProgress) rolloutCheck {
	return rolloutCheck{name: GateGatewayTraffic, run: func(ctx context.Context, _ verifyv1.VerificationRequest) (verifyv1.VerificationResult, error) {
		var err error
		if p.Pending != nil && p.Pending.Key == reviewedGatewayKey(rolloutID, "promote") {
			_, err = e.observeGatewayPromotion(ctx, rolloutID, p)
		} else {
			err = e.checkReviewedGateway(ctx, p)
		}
		switch {
		case err == nil:
			return verificationResult(verifyv1.VerdictPass, "reviewed Gateway exposure confirmed"), nil
		case errors.Is(err, ErrDeploymentState):
			return verificationResult(verifyv1.VerdictFail, "reviewed Gateway exposure changed"), nil
		default:
			return verificationResult(verifyv1.VerdictInconclusive, "reviewed Gateway exposure could not be confirmed"), nil
		}
	}}
}
