package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

type catalogDriftWatch struct {
	deploy deploy.DeploymentService
	policy *security.Policy
}

// WithCatalogDrift enables read-only release observation for catalog watches.
func WithCatalogDrift(svc deploy.DeploymentService, policy *security.Policy) WatcherOption {
	return func(w *Watcher) {
		w.catalog = &catalogDriftWatch{deploy: svc, policy: policy}
	}
}

func (w *Watcher) tickCatalog(ctx context.Context, r *watched, changed bool) RepoOutcome {
	out := RepoOutcome{Repo: r.spec.Name, Changed: changed}
	if w.catalog == nil || w.catalog.policy == nil {
		out.Err = errors.New("watch: catalog service and policy required")
		return out
	}
	rel, err := loadDesiredRelease(r.src.Dir(), r.spec.Ref.Path)
	if err != nil {
		out.Err = err
		return out
	}
	actor := identity.Principal{ID: "gitops:" + r.spec.Name, Type: identity.PrincipalSystem}
	who := rollout.Identity{Kind: string(actor.Type), Name: actor.ID}
	authorize := func(target config.Target) error {
		return w.catalog.policy.Authorize(who, security.PermStatus, security.Scope{Env: target.Env, TargetRef: target.Ref})
	}
	observation, err := w.catalog.deploy.ObserveDesiredRelease(ctx, r.spec.CatalogEnvironment, rel, actor, authorize)
	if !errors.Is(err, engine.ErrTargetBusy) {
		out.Err = err
		out.Outcome.Drift = observation.Drifted
	}
	if err == nil && observation.Transition != "" && w.logf != nil && r.spec.CatalogMode != CatalogDetect {
		w.logf("reconcile %s: %s for %s in %s", r.spec.Name, observation.Transition, rel, r.spec.CatalogEnvironment)
	}
	if err == nil && observation.Incident != "" && r.spec.CatalogMode == CatalogReconcile {
		out.Outcome.Rollout, err = w.catalog.deploy.ReconcileDesiredRelease(ctx, r.spec.CatalogEnvironment, rel, actor, observation,
			func(t config.Target) error {
				scope := security.Scope{Env: t.Env, TargetRef: t.Ref}
				for _, perm := range []security.Permission{security.PermPlan, security.PermApply, security.PermPromote} {
					if err := w.catalog.policy.Authorize(who, perm, scope); err != nil {
						return err
					}
				}
				return nil
			})
		if !errors.Is(err, engine.ErrTargetBusy) {
			out.Err = err
		}
	}
	return out
}

func loadDesiredRelease(dir, path string) (identity.ReleaseID, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("watch: open checkout: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(path)
	if err != nil {
		return "", fmt.Errorf("watch: open desired release: %w", err)
	}
	defer func() { _ = file.Close() }()
	const maxSize = 4096
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxSize {
		return "", errors.New("watch: expected a small regular desired release file")
	}
	var desired struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		ReleaseID  string `json:"releaseId"`
	}
	dec := json.NewDecoder(io.LimitReader(file, maxSize+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&desired); err != nil {
		return "", errors.New("watch: invalid DesiredRelease JSON")
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return "", errors.New("watch: expected a single DesiredRelease object")
	}
	if desired.APIVersion != config.SchemaVersion || desired.Kind != "DesiredRelease" {
		return "", errors.New("watch: expected a v1 DesiredRelease")
	}
	releaseID, err := identity.ParseReleaseID(desired.ReleaseID)
	if err != nil {
		return "", errors.New("watch: DesiredRelease requires a catalog release ID")
	}
	return releaseID, nil
}
