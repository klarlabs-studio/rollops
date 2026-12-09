package reconcile

import (
	"context"
	"fmt"
	"io/fs"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

// CatalogBatchEntry maps a desired release file in the watched revision to a catalog environment.
type CatalogBatchEntry struct {
	Environment identity.EnvironmentID `json:"environmentId"`
	Path        string                 `json:"path"`
	Mode        config.CatalogMode     `json:"catalogMode,omitempty"`
	MarkerOnly  *bool                  `json:"catalogMarkerOnly,omitempty"`
}

type catalogBatchMember struct {
	watch   watched
	desired config.DesiredRelease
}

func catalogWatchEntries(spec RepoSpec) ([]CatalogBatchEntry, error) {
	if len(spec.CatalogBatch) == 0 {
		if spec.CatalogEnvironment == "" {
			return nil, nil
		}
		return []CatalogBatchEntry{{Environment: spec.CatalogEnvironment, Path: spec.Ref.Path}}, nil
	}
	if spec.CatalogEnvironment != "" || spec.Ref.Path != "" {
		return nil, fmt.Errorf("watch: repo %q must put every environment and path in catalogBatch", spec.Name)
	}
	paths := make(map[string]bool)
	for _, entry := range spec.CatalogBatch {
		if _, err := identity.ParseEnvironmentID(string(entry.Environment)); err != nil {
			return nil, fmt.Errorf("watch: repo %q catalogBatch requires an environment ID for each file", spec.Name)
		}
		if !fs.ValidPath(entry.Path) || entry.Path == "." || paths[entry.Path] {
			return nil, fmt.Errorf("watch: repo %q catalogBatch requires unique repository-relative file paths", spec.Name)
		}
		switch entry.Mode {
		case "", config.CatalogDetect, config.CatalogAlert, config.CatalogReconcile:
		default:
			return nil, fmt.Errorf("watch: repo %q has an invalid catalogBatch member mode", spec.Name)
		}
		paths[entry.Path] = true
	}
	return spec.CatalogBatch, nil
}

func (w *Watcher) tickCatalogBatch(ctx context.Context, r *watched, changed bool) []RepoOutcome {
	batch := RepoOutcome{Repo: r.spec.Name, Changed: changed}
	fail := func(err error) []RepoOutcome {
		batch.Err = err
		return []RepoOutcome{batch}
	}
	members := make([]catalogBatchMember, 0, len(r.spec.CatalogBatch))
	for _, entry := range r.spec.CatalogBatch {
		desired, err := loadDesiredRelease(r.src.Dir(), entry.Path)
		if err != nil {
			return fail(fmt.Errorf("%s: %w", entry.Path, err))
		}
		child := *r
		child.spec.CatalogEnvironment = entry.Environment
		child.spec.Ref.Path = entry.Path
		if entry.Mode != "" {
			child.spec.CatalogMode = entry.Mode
		}
		if entry.MarkerOnly != nil {
			child.spec.CatalogMarkerOnly = *entry.MarkerOnly
		}
		// The workload first, as for a single declaration (ADR-0012), so the
		// entry's image release plans against the Deployment of this commit.
		if err := w.declareCatalogWorkload(ctx, &child, desired); err != nil {
			return fail(err)
		}
		if desired, err = w.declareCatalogRelease(ctx, &child, desired); err != nil {
			return fail(err)
		}
		members = append(members, catalogBatchMember{watch: child, desired: desired})
	}
	if changed {
		w.failures.clearRepo(r.spec.Name)
	}
	if msg, held := w.failures.held(r.spec.Name); held {
		batch.held = true
		return fail(fmt.Errorf("%s", msg))
	}
	if err := w.preflightCatalogBatch(ctx, r.spec.Name, members); err != nil {
		return fail(err)
	}
	w.failures.clear(r.spec.Name)
	outcomes := make([]RepoOutcome, 0, len(members))
	for _, member := range members {
		out := RepoOutcome{Repo: r.spec.Name + "/" + member.watch.spec.Ref.Path, Changed: changed}
		outcomes = append(outcomes, w.tickCatalogDesired(ctx, &member.watch, member.desired, out))
	}
	return outcomes
}

func (w *Watcher) preflightCatalogBatch(ctx context.Context, repo string, members []catalogBatchMember) error {
	actor := rollout.Identity{Kind: string(identity.PrincipalSystem), Name: "gitops:" + repo}
	status := w.catalog.authorize(actor, security.PermStatus)
	var failures []error
	for _, member := range members {
		spec, desired := member.watch.spec, member.desired
		if spec.CatalogMode != config.CatalogReconcile || desired.ContinueOnFailure {
			continue
		}
		mutation := w.catalog.authorizeMutation(actor, desired)
		authorize := func(t config.Target) error {
			if err := status(t); err != nil {
				return err
			}
			return mutation(t)
		}
		if err := w.catalog.deploy.PreflightDesiredRelease(ctx, spec.CatalogEnvironment, desired, authorize); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", spec.Ref.Path, err))
		}
	}
	if len(failures) > 0 {
		return &preflightRefusal{
			message: fmt.Sprintf("catalog preflight refused %s: %d gating release(s) would not apply; first refusal: %v", repo, len(failures), failures[0]),
			causes:  failures,
		}
	}
	return nil
}
