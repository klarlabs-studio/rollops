// Package plugin binds subprocesses that serve the typed Target v1 contract.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/pluginhost"
	pub "go.klarlabs.de/rollops/pkg/plugin"
	"go.klarlabs.de/rollops/pkg/target/rollopstargetv1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
	"go.klarlabs.de/rollops/pkg/target/v1grpc"
)

// launch verifies the plugin's pin, safety policy, and target capability.
func launch(cfg config.Target) (*pluginhost.Process, pub.Manifest, error) {
	fail := func(err error) (*pluginhost.Process, pub.Manifest, error) {
		return nil, pub.Manifest{}, fmt.Errorf("plugin: target %q: %w", cfg.Ref, err)
	}

	binary, err := targetBinary(cfg)
	if err != nil {
		return fail(err)
	}
	real, err := filepath.EvalSymlinks(binary)
	if err != nil {
		return fail(fmt.Errorf("resolve binary: %w", err))
	}
	pin, _ := cfg.Spec["sha256"].(string)
	if err := pluginhost.VerifyArtifact(real, pin); err != nil {
		return fail(err)
	}
	policy := pluginhost.DefaultPolicy()
	proc, err := pluginhost.Launch(context.Background(), real, policy.AllowedEnvVars)
	if err != nil {
		return fail(err)
	}
	mctx, cancel := context.WithTimeout(context.Background(), pluginhost.ManifestTimeout)
	m, err := proc.Client.Manifest(mctx)
	cancel()
	if err != nil {
		_ = proc.Close()
		return fail(err)
	}
	if err := policy.Validate(m); err != nil {
		_ = proc.Close()
		return fail(err)
	}
	if !pluginhost.HasCapability(m, pub.CapabilityTarget) {
		_ = proc.Close()
		return fail(fmt.Errorf("plugin %q does not declare the %q capability", m.Name, pub.CapabilityTarget))
	}
	return proc, m, nil
}

// BuildTyped binds a Target v1 plugin and resolves its active capabilities
// against the ceiling in its manifest.
func BuildTyped(cfg config.Target) (*targetv1.Bound, error) {
	proc, m, err := launch(cfg)
	if err != nil {
		return nil, err
	}

	contract, typed := m.Contract(pub.ContractTarget)
	if !typed {
		_ = proc.Close()
		return nil, fmt.Errorf("plugin: target %q: plugin %q must declare target contract v1; rebuild it with plugin.ServeTargetV1",
			cfg.Ref, m.Name)
	}
	if contract.Version != pub.ContractTargetVersion {
		_ = proc.Close()
		return nil, fmt.Errorf("plugin: target %q: plugin %q serves target contract v%d, which this host does not speak",
			cfg.Ref, m.Name, contract.Version)
	}

	meta := targetv1.Metadata{Kind: "plugin", Name: cfg.Ref, Version: m.Version}

	inner := v1grpc.NewClient(rollopstargetv1.NewTargetClient(proc.Conn()), meta)

	cctx, cancel := context.WithTimeout(context.Background(), pluginhost.ManifestTimeout)
	claimed, err := inner.Capabilities(cctx)
	cancel()
	if err != nil {
		_ = proc.Close()
		return nil, fmt.Errorf("plugin: target %q: capabilities: %w", cfg.Ref, err)
	}

	ceiling, _ := targetv1.ParseCapabilities(contract.Capabilities)
	bound := targetv1.NewNarrowedBound(inner, ceiling, claimed, targetv1.OnClose(proc.Close))
	if _, installed := cfg.Spec["installedBinary"]; installed && !bound.Can(targetv1.CapabilityFileArtifact) {
		_ = bound.Close()
		return nil, targetv1.Unsupported("Build", targetv1.CapabilityFileArtifact)
	}
	if overclaims := bound.Overclaimed(); len(overclaims) > 0 {
		slog.Warn("target capabilities exceed the plugin manifest", "target", cfg.Ref, "capabilities", overclaims)
	}
	return bound, nil
}

// targetBinary resolves a catalog reference within the operator's installation
// directory. Catalog callers can select a pinned plugin by name.
func targetBinary(cfg config.Target) (string, error) {
	raw, installed := cfg.Spec["installedBinary"]
	if !installed {
		binary, _ := cfg.Spec["binary"].(string)
		if binary == "" {
			return "", errors.New("spec.binary is required")
		}
		return binary, nil
	}
	name, _ := raw.(string)
	if !pluginhost.ValidInstalledName(name) {
		return "", errors.New("provide an installed plugin name")
	}
	dir := pluginhost.InstallationDir()
	if !filepath.IsAbs(dir) {
		return "", errors.New("the plugin installation directory must be absolute")
	}
	binary := filepath.Join(dir, name)
	info, err := os.Lstat(binary)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("expected a regular plugin file in the installation directory")
	}
	return binary, nil
}
