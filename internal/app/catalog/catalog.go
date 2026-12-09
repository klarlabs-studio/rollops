// Package catalog registers the immutable inputs and mutable namespaces used
// by the deployment service.
package catalog

import (
	"context"
	"errors"
	"fmt"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

// ErrInvalid records a domain validation failure in a submitted resource.
var ErrInvalid = errors.New("invalid catalog resource")

type Repositories interface {
	port.Transactor
	Events() port.EventLog
	Projects() port.ProjectRepository
	Environments() port.EnvironmentRepository
	Artifacts() port.ArtifactRepository
	Releases() port.ReleaseRepository
}

type Service struct {
	repos Repositories
	ids   identity.Generator
	clock identity.Clock
}

func New(repos Repositories) Service {
	return Service{repos: repos, ids: identity.NewGenerator(), clock: identity.NewSystemClock()}
}

func (s Service) CreateProject(ctx context.Context, by identity.Principal, input project.Project) (project.Project, error) {
	p, err := project.New(s.ids, s.clock, input)
	if err != nil {
		return project.Project{}, invalid(err)
	}
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		p.Revision, err = s.repos.Projects().Create(ctx, p)
		if err != nil {
			return err
		}
		return s.record(ctx, by, event.ProjectCreated, event.AggregateProject, string(p.ID))
	})
	return p, err
}

func (s Service) CreateEnvironment(ctx context.Context, by identity.Principal, input environment.Environment) (environment.Environment, error) {
	e, err := environment.New(s.ids, input)
	if err != nil {
		return environment.Environment{}, invalid(err)
	}
	for _, target := range e.Targets {
		if err := inlineKubernetes(target); err != nil {
			return environment.Environment{}, invalid(err)
		}
		if target.Prometheus != nil {
			if err := config.ValidatePrometheusCheck(*target.Prometheus); err != nil {
				return environment.Environment{}, invalid(err)
			}
		}
		if target.MetricPlugin != nil {
			if err := config.ValidateMetricPluginCheck(*target.MetricPlugin); err != nil {
				return environment.Environment{}, invalid(err)
			}
		}
	}
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		e.Revision, err = s.repos.Environments().Create(ctx, e)
		if err != nil {
			return err
		}
		return s.record(ctx, by, event.EnvironmentCreated, event.AggregateEnvironment, string(e.ID))
	})
	return e, err
}

func (s Service) RegisterArtifact(ctx context.Context, by identity.Principal, input artifact.Artifact) (artifact.Artifact, error) {
	a, err := artifact.New(s.ids, s.clock, input)
	if err != nil {
		return artifact.Artifact{}, invalid(err)
	}
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		err := s.repos.Artifacts().Create(ctx, a)
		if errors.Is(err, port.ErrAlreadyExists) {
			a, err = s.repos.Artifacts().GetByDigest(ctx, a.ProjectID, a.Kind, a.Digest.String())
			return err
		}
		if err != nil {
			return err
		}
		return s.record(ctx, by, event.ArtifactRegistered, event.AggregateArtifact, string(a.ID))
	})
	return a, err
}

func (s Service) CreateRelease(ctx context.Context, by identity.Principal, input release.Release) (release.Release, error) {
	r, err := release.New(s.ids, s.clock, by, input)
	if err != nil {
		return release.Release{}, invalid(err)
	}
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := s.repos.Releases().Create(ctx, r); err != nil {
			return err
		}
		return s.record(ctx, by, event.ReleaseCreated, event.AggregateRelease, string(r.ID))
	})
	return r, err
}

// inlineKubernetes refuses, at review, a Kubernetes binding whose inline
// manifest the deployment planner would refuse on every reconcile. A binding
// without a manifest deploys manifest bundles and Helm charts instead.
func inlineKubernetes(target environment.TargetBinding) error {
	_, inline := target.Config["manifest"]
	if target.Driver != "kubernetes" || !inline {
		return nil
	}
	literal := func(key string) (string, error) {
		v, err := target.Config[key].Resolve(nil)
		if err != nil || target.Config[key].IsSecret() {
			return "", fmt.Errorf("target binding %q: config %q must be a literal", target.Name, key)
		}
		return v, nil
	}
	values := map[string]string{}
	keys := []string{"manifest", "namespace", "resource"}
	if _, named := target.Config["container"]; named {
		keys = append(keys, "container")
	}
	for _, key := range keys {
		v, err := literal(key)
		if err != nil {
			return err
		}
		values[key] = v
	}
	if _, err := kubernetes.ValidateInlineWorkload(values["manifest"], values["namespace"], values["resource"], values["container"]); err != nil {
		return fmt.Errorf("target binding %q: inline manifest: %w", target.Name, err)
	}
	return nil
}

func invalid(err error) error { return fmt.Errorf("%w: %w", ErrInvalid, err) }

func (s Service) record(ctx context.Context, by identity.Principal, kind event.Type, aggregate event.AggregateType, id string) error {
	e, err := event.New(s.ids, s.clock, by, event.Event{
		Type: kind, AggregateType: aggregate, AggregateID: id,
	})
	if err != nil {
		return err
	}
	_, err = s.repos.Events().Append(ctx, e)
	return err
}
