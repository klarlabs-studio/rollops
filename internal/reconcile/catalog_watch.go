package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/provenance"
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

// WithDeclarationAdmission verifies releases declared in Git before they are
// registered (ADR-0010). Without it, declared releases are refused.
func WithDeclarationAdmission(admission deploy.Admission) WatcherOption {
	return func(w *Watcher) { w.admission = admission }
}

// WithWatchKeyAdmission lets a watch with its own admission key verify its
// declared releases with that key alone (ADR-0013). keyed returns the admission
// for one key; the fleet admission stays the default for every other watch.
func WithWatchKeyAdmission(keyed func(keyPath string) deploy.Admission) WatcherOption {
	return func(w *Watcher) { w.watchKeyAdmission = keyed }
}

// admissionFor returns the admission that verifies r's declarations. A watch
// without a key uses the fleet admission. A watch with one uses an admission
// for that key alone, and is refused, never verified with the fleet key, when
// the daemon cannot derive one. A batch member is a copy of its watch's state,
// so it carries the watch's key and no other.
func (w *Watcher) admissionFor(r *watched) deploy.Admission {
	key := r.spec.AdmissionKeyFile
	switch {
	case key == "":
		return w.admission
	case w.admission == nil:
		return nil // not configured: refused as such
	case w.watchKeyAdmission == nil:
		return refusedAdmission{fmt.Errorf("watch %s names admission key %s, but this daemon cannot verify with a watch key", r.spec.Name, key)}
	}
	return w.watchKeyAdmission(key)
}

// refusedAdmission refuses every artifact with one reason.
type refusedAdmission struct{ err error }

func (r refusedAdmission) Admit(context.Context, string, provenance.SourceRevision) (string, error) {
	return "", r.err
}

func (r refusedAdmission) AdmitBuilt(context.Context, string, string) (string, string, error) {
	return "", "", r.err
}

func (w *Watcher) tickCatalog(ctx context.Context, r *watched, changed bool) RepoOutcome {
	out := RepoOutcome{Repo: r.spec.Name, Changed: changed}
	if w.catalog == nil || w.catalog.policy == nil {
		out.Err = errors.New("watch: catalog service and policy required")
		return out
	}
	desired, err := loadDesiredRelease(r.src.Dir(), r.spec.Ref.Path)
	if err == nil {
		err = w.declareCatalogWorkload(ctx, r, desired)
	}
	if err == nil {
		desired, err = w.declareCatalogRelease(ctx, r, desired)
	}
	if err != nil {
		out.Err = err
		return out
	}
	return w.tickCatalogDesired(ctx, r, desired, out)
}

// declareCatalogWorkload projects the workload a declaration names onto the
// environment's binding (ADR-0012), before the release is resolved, so an
// image release plans against the Deployment of the same commit.
func (w *Watcher) declareCatalogWorkload(ctx context.Context, r *watched, desired config.DesiredRelease) error {
	if desired.Workload == nil {
		return nil
	}
	workload := *desired.Workload
	if err := workload.Validate(); err != nil {
		return fmt.Errorf("watch: %s: %w", r.spec.Ref.Path, err)
	}
	file, err := readWorkloadFile(r.src.Dir(), workload.Manifest)
	if err != nil {
		return fmt.Errorf("watch: %s: %w", r.spec.Ref.Path, err)
	}
	head, err := r.src.Head(ctx)
	if err != nil {
		return fmt.Errorf("watch: read declaration commit: %w", err)
	}
	actor := identity.Principal{ID: "gitops:" + r.spec.Name, Type: identity.PrincipalSystem}
	who := rollout.Identity{Kind: string(actor.Type), Name: actor.ID}
	origin := deploy.DeclarationOrigin{Repository: r.spec.URL, Path: workload.Manifest, Commit: head}
	changed, err := w.catalog.deploy.DeclareWorkload(ctx, r.spec.CatalogEnvironment, workload, file, actor,
		w.catalog.authorize(who, security.PermDeclareCatalog), origin)
	if err != nil {
		return fmt.Errorf("watch: %s: %w", r.spec.Ref.Path, err)
	}
	if changed && w.logf != nil {
		w.logf("reconcile %s: %s declares workload %s (container %s) at %s", r.spec.Name, r.spec.Ref.Path, workload.Manifest, workload.Container, head)
	}
	return nil
}

// workloadMaxBytes bounds a reviewed workload file (ADR-0012).
const workloadMaxBytes = 256 << 10

// readWorkloadFile reads a workload file from the checkout. os.Root keeps the
// path, and any symlink it crosses, inside the checkout.
func readWorkloadFile(dir, path string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open checkout: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open workload manifest %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > workloadMaxBytes {
		return nil, fmt.Errorf("workload manifest %s must be a regular file of at most %d bytes", path, workloadMaxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, workloadMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read workload manifest %s: %w", path, err)
	}
	if len(data) > workloadMaxBytes {
		return nil, fmt.Errorf("workload manifest %s must be a regular file of at most %d bytes", path, workloadMaxBytes)
	}
	return data, nil
}

// declareCatalogRelease resolves release content declared in Git to its
// catalog release, registering it when admission verifies it. The watch then
// proceeds exactly as for a declared releaseId.
func (w *Watcher) declareCatalogRelease(ctx context.Context, r *watched, desired config.DesiredRelease) (config.DesiredRelease, error) {
	if desired.Release == nil {
		return desired, nil
	}
	head, err := r.src.Head(ctx)
	if err != nil {
		return desired, fmt.Errorf("watch: read declaration commit: %w", err)
	}
	actor := identity.Principal{ID: "gitops:" + r.spec.Name, Type: identity.PrincipalSystem}
	who := rollout.Identity{Kind: string(actor.Type), Name: actor.ID}
	origin := deploy.DeclarationOrigin{Repository: r.spec.URL, Path: r.spec.Ref.Path, Commit: head}
	id, err := w.catalog.deploy.DeclareRelease(ctx, r.spec.CatalogEnvironment, desired, actor,
		w.catalog.authorize(who, security.PermDeclareCatalog), w.admissionFor(r), origin)
	if err != nil {
		return desired, fmt.Errorf("watch: %s: %w", r.spec.Ref.Path, err)
	}
	if desired.ReleaseID == "" && w.logf != nil {
		w.logf("reconcile %s: %s declares %s", r.spec.Name, r.spec.Ref.Path, id)
	}
	desired.ReleaseID = id
	return desired, nil
}

func (w *Watcher) tickCatalogDesired(ctx context.Context, r *watched, desired config.DesiredRelease, out RepoOutcome) RepoOutcome {
	actor := identity.Principal{ID: "gitops:" + r.spec.Name, Type: identity.PrincipalSystem}
	who := rollout.Identity{Kind: string(actor.Type), Name: actor.ID}
	authorize := w.catalog.authorize(who, security.PermStatus)
	wait, err := w.catalog.deploy.WithPromotedDependencies(ctx, r.spec.CatalogEnvironment, desired.DependsOn, authorize, func() error {
		out = w.tickCatalogRelease(ctx, r, desired, actor, who, authorize, out)
		return out.Err
	})
	out.WaitingOn, out.Err = wait, err
	return out
}

func (w *Watcher) tickCatalogRelease(ctx context.Context, r *watched, desired config.DesiredRelease, actor identity.Principal,
	who rollout.Identity, authorize func(config.Target) error, out RepoOutcome) RepoOutcome {
	authorizeMutation := w.catalog.authorizeMutation(who, desired)
	observation, err := w.catalog.deploy.ObserveDesiredRelease(ctx, r.spec.CatalogEnvironment, desired, actor, authorize, r.spec.CatalogMarkerOnly)
	if err == nil {
		w.reportUnrecordedCheck(r.spec.Name, observation.RecordErr)
	}
	if !errors.Is(err, engine.ErrTargetBusy) && !errors.Is(err, engine.ErrTargetRetired) {
		out.Err = err
		out.Outcome.Drift = observation.Drifted
	}
	if err == nil && observation.Transition != "" && w.logf != nil && r.spec.CatalogMode != config.CatalogDetect {
		w.logf("reconcile %s: %s for %s in %s", r.spec.Name, observation.Transition, desired.ReleaseID, r.spec.CatalogEnvironment)
	}
	if err == nil && observation.Incident != "" && r.spec.CatalogMode == config.CatalogReconcile {
		out.Outcome.Rollout, err = w.catalog.deploy.ReconcileDesiredRelease(ctx, r.spec.CatalogEnvironment, desired.ReleaseID, actor, observation, authorizeMutation)
		out.Outcome.Reconciled = err == nil && out.Outcome.Rollout != nil
		if !errors.Is(err, engine.ErrTargetBusy) && !errors.Is(err, engine.ErrTargetRetired) {
			out.Err = err
		}
	}
	if err == nil && observation.Target.Ref != "" && !observation.Drifted && w.imageAuto != nil && desired.ImagePolicy != nil && r.spec.CatalogMode == config.CatalogReconcile {
		var imageErr error
		out.ImageAutomation, out.ImageAutomationReason, imageErr = w.advanceCatalogImage(ctx, r, desired, authorize, authorizeMutation)
		w.reportImageAutomation(r, out.ImageAutomation, imageErr, out.ImageAutomationReason)
	}
	return out
}

func (c *catalogDriftWatch) authorize(actor rollout.Identity, permissions ...security.Permission) func(config.Target) error {
	return func(t config.Target) error {
		scope := security.Scope{Env: t.Env, TargetRef: t.Ref}
		for _, perm := range permissions {
			if err := c.policy.Authorize(actor, perm, scope); err != nil {
				return err
			}
		}
		return nil
	}
}

func (c *catalogDriftWatch) authorizeMutation(actor rollout.Identity, desired config.DesiredRelease) func(config.Target) error {
	permissions := []security.Permission{security.PermPlan, security.PermApply, security.PermPromote}
	if desired.AutomaticRollback {
		permissions = append(permissions, security.PermRollback)
	}
	return c.authorize(actor, permissions...)
}

const desiredReleaseMaxBytes = 4096

func loadDesiredRelease(dir, path string) (config.DesiredRelease, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return config.DesiredRelease{}, fmt.Errorf("watch: open checkout: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(path)
	if err != nil {
		return config.DesiredRelease{}, fmt.Errorf("watch: open desired release: %w", err)
	}
	defer func() { _ = file.Close() }()
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > desiredReleaseMaxBytes {
		return config.DesiredRelease{}, errors.New("watch: expected a small regular desired release file")
	}
	var desired config.DesiredRelease
	dec := json.NewDecoder(io.LimitReader(file, desiredReleaseMaxBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&desired); err != nil {
		return config.DesiredRelease{}, errors.New("watch: invalid DesiredRelease JSON")
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return config.DesiredRelease{}, errors.New("watch: expected a single DesiredRelease object")
	}
	if desired.APIVersion != config.SchemaVersion || desired.Kind != config.KindDesiredRelease {
		return config.DesiredRelease{}, errors.New("watch: expected a v1 DesiredRelease")
	}
	if desired.ReleaseID == "" && desired.Release == nil {
		return config.DesiredRelease{}, errors.New("watch: DesiredRelease requires a catalog release ID or a declared release")
	}
	if desired.ReleaseID != "" {
		if _, err := identity.ParseReleaseID(string(desired.ReleaseID)); err != nil {
			return config.DesiredRelease{}, errors.New("watch: DesiredRelease requires a catalog release ID")
		}
	}
	if desired.Release != nil {
		if err := desired.Release.Validate(); err != nil {
			return config.DesiredRelease{}, fmt.Errorf("watch: %w", err)
		}
	}
	if desired.ActivateAfterDeployment != "" {
		if _, err := identity.ParseDeploymentID(string(desired.ActivateAfterDeployment)); err != nil {
			return config.DesiredRelease{}, errors.New("watch: activateAfterDeployment requires a v1 deployment ID")
		}
	}
	if err := config.ValidateDependencies("", desired.DependsOn); err != nil {
		return config.DesiredRelease{}, err
	}
	if desired.ImagePolicy != nil {
		if err := desired.ImagePolicy.Validate(); err != nil {
			return config.DesiredRelease{}, err
		}
		if desired.ActivateAfterDeployment != "" {
			return config.DesiredRelease{}, errors.New("watch: image automation requires an independently active desired release")
		}
	}
	switch desired.Strategy {
	case "", deployment.StrategyRolling, deployment.StrategyCanary, deployment.StrategyDirect, deployment.StrategyBlueGreen:
		return desired, nil
	default:
		return config.DesiredRelease{}, errors.New("watch: DesiredRelease requires a rolling, direct, canary, or blue_green strategy")
	}
}

// reportUnrecordedCheck logs a drift check whose result could not be recorded
// for the drift report, as lasting failures are logged: named, escalated once,
// reminded of hourly. The check and its drift transition stand regardless.
func (w *Watcher) reportUnrecordedCheck(repo string, err error) {
	if err == nil {
		w.recordFailures.clear(repo)
		return
	}
	if w.logf == nil {
		return
	}
	switch w.recordFailures.noteError(repo, err) {
	case failFresh:
		if w.recordFailures.n[repo] == 1 {
			w.logf("reconcile %s: drift check not recorded for the dashboard and alerts: %v", repo, err)
		}
	case failEscalate:
		w.logf("reconcile %s: drift checks still not recorded after %d polls: %v", repo, stuckAfterCycles, err)
	case failRemind:
		w.logf("reconcile %s: drift checks still not recorded, still failing for %s: %v", repo, w.recordFailures.failingFor(repo).Round(time.Minute), err)
	case failQuiet:
	}
}
