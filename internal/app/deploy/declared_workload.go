package deploy

import (
	"context"
	"fmt"
	"maps"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

// DeclareWorkload projects a workload declared in Git onto the environment's
// Kubernetes binding (ADR-0012). file is the reviewed workload file read from
// the declaration's checkout; the Deployment the binding names is selected
// from it, normalised and checked against the inline contract with the named
// container. An unchanged workload writes nothing. A changed one replaces the
// binding's manifest and container, records where and at which commit it was
// declared, and appends environment.binding.declared, in one transaction.
//
// authorize is called for the environment's target before anything is read
// or written, and must enforce catalog.declare for that target.
func (s DeploymentService) DeclareWorkload(ctx context.Context, envID identity.EnvironmentID, workload config.DeclaredWorkload,
	file []byte, by identity.Principal, authorize func(config.Target) error, origin DeclarationOrigin) (bool, error) {
	if err := workload.Validate(); err != nil {
		return false, err
	}
	if err := by.Validate(); err != nil {
		return false, err
	}
	if authorize == nil {
		return false, ErrPolicyRefused
	}
	env, err := s.repos.Environments().Get(ctx, envID)
	if err != nil {
		return false, err
	}
	target, err := environmentTarget(env)
	if err != nil {
		return false, err
	}
	if target.Kind != "kubernetes" {
		return false, fmt.Errorf("%w: a workload declares a Kubernetes Deployment, and target %s uses %s", ErrUnsupportedPlan, target.Ref, target.Kind)
	}
	if err := authorize(target); err != nil {
		return false, err
	}
	manifest, err := declaredManifest(env.Targets[0], workload, file)
	if err != nil {
		return false, err
	}
	if literal(env.Targets[0], "manifest") == manifest && literal(env.Targets[0], "container") == workload.Container {
		return false, nil
	}
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		env, err := s.repos.Environments().Get(ctx, envID)
		if err != nil {
			return err
		}
		binding := env.Targets[0]
		binding.Config = maps.Clone(binding.Config)
		binding.Config["manifest"] = value.Literal(manifest)
		binding.Config["container"] = value.Literal(workload.Container)
		binding.Labels = maps.Clone(binding.Labels)
		if binding.Labels == nil {
			binding.Labels = map[string]string{}
		}
		binding.Labels[AnnotationDeclaredIn] = redactedRepository(origin.Repository) + "#" + workload.Manifest
		binding.Labels[AnnotationDeclaredAt] = origin.Commit
		if err := binding.Validate(); err != nil {
			return err
		}
		env.Targets = []environment.TargetBinding{binding}
		if _, err := s.repos.Environments().Update(ctx, env); err != nil {
			return err
		}
		return s.appendCatalogEvent(ctx, by, event.EnvironmentBindingDeclared, event.AggregateEnvironment, string(env.ID))
	})
	return err == nil, err
}

// declaredManifest selects and checks the Deployment the binding names.
func declaredManifest(binding environment.TargetBinding, workload config.DeclaredWorkload, file []byte) (string, error) {
	namespace, resource := literal(binding, "namespace"), literal(binding, "resource")
	if namespace == "" || resource == "" {
		return "", fmt.Errorf("%w: the binding needs a literal namespace and resource to select the declared workload", ErrUnsupportedPlan)
	}
	manifest, err := kubernetes.SelectDeployment(file, namespace, resource)
	if err == nil {
		_, err = kubernetes.ValidateInlineWorkload(manifest, namespace, resource, workload.Container)
	}
	if err != nil {
		return "", fmt.Errorf("workload %s: %w", workload.Manifest, err)
	}
	return manifest, nil
}

// literal returns a binding setting's literal value, or "" for a missing or
// secret-referenced one.
func literal(binding environment.TargetBinding, key string) string {
	ref, ok := binding.Config[key]
	if !ok {
		return ""
	}
	v, err := ref.Resolve(nil)
	if err != nil {
		return ""
	}
	return v
}
