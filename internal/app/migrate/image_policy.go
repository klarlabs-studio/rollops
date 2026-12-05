package migrate

import (
	"slices"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
)

func translateImagePolicy(old *config.ImagePolicy, app artifact.Artifact, version string) *config.DesiredReleaseImagePolicy {
	if old == nil || old.Mode == "none" || app.Kind != artifact.KindOCIImage {
		return nil
	}
	policy := config.DesiredReleaseImagePolicy{
		Mode: old.Mode, Pattern: old.Pattern, Writeback: old.Writeback,
		AllowedRegistries: slices.Clone(old.AllowedRegistries),
	}
	if policy.Writeback == "" {
		policy.Writeback = config.WritebackPush
	}
	ref, _, _ := strings.Cut(strings.TrimPrefix(app.Locator, "oci://"), "@")
	var tag string
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		tag = ref[i+1:]
	}
	if old.Mode == "digest" {
		policy.Tag = tag
		if policy.Tag == "" {
			policy.Tag = "latest"
		}
	} else if !config.IsStableImageVersion(tag) || strings.TrimPrefix(tag, "v") != strings.TrimPrefix(version, "v") {
		return nil
	}
	if policy.Validate() != nil {
		return nil
	}
	return &policy
}
