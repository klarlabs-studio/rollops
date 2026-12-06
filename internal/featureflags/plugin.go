package featureflags

import (
	"context"
	"fmt"
	"path/filepath"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/pluginhost"
	pub "go.klarlabs.de/rollops/pkg/plugin"
)

func launchFlagProvider(ctx context.Context, cfg *config.FeatureFlags) (*pluginhost.Process, pub.Manifest, error) {
	if cfg == nil {
		return nil, pub.Manifest{}, fmt.Errorf("featureflags: nil config")
	}
	real, err := filepath.EvalSymlinks(cfg.Plugin)
	if err != nil {
		return nil, pub.Manifest{}, fmt.Errorf("featureflags: resolve plugin: %w", err)
	}
	if err := pluginhost.VerifyArtifact(real, cfg.SHA256); err != nil {
		return nil, pub.Manifest{}, fmt.Errorf("featureflags: %w", err)
	}
	policy := pluginhost.DefaultPolicy()
	proc, err := pluginhost.Launch(ctx, real, policy.AllowedEnvVars)
	if err != nil {
		return nil, pub.Manifest{}, fmt.Errorf("featureflags: %w", err)
	}
	// The manifest bound stays relative to now rather than inheriting a caller deadline
	// wholesale, but a caller whose deadline is sooner still wins — the shorter of the
	// two applies, which is what WithTimeout on a ctx that already has a deadline does.
	mctx, cancel := context.WithTimeout(ctx, pluginhost.ManifestTimeout)
	m, err := proc.Client.Manifest(mctx)
	cancel()
	if err != nil {
		_ = proc.Close()
		return nil, pub.Manifest{}, fmt.Errorf("featureflags: %w", err)
	}
	if err := policy.Validate(m); err != nil {
		_ = proc.Close()
		return nil, pub.Manifest{}, fmt.Errorf("featureflags: %w", err)
	}
	return proc, m, nil
}
