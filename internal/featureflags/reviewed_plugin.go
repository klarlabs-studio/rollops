package featureflags

import (
	"context"
	"encoding/json"
	"errors"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/pluginhost"
	"go.klarlabs.de/rollops/pkg/plugin"
)

// ReviewedProvider is a pinned provider that supports read-only observation and
// replay-safe conditional updates.
type ReviewedProvider interface {
	plugin.ReviewedFlagProvider
	Close() error
}

type reviewedProvider struct {
	proc *pluginhost.Process
}

// BuildReviewedProvider launches a provider with both reviewed v1 operations.
// A plugin declaring only unconditional writes cannot be used with a plan.
func BuildReviewedProvider(ctx context.Context, cfg *config.FeatureFlags) (ReviewedProvider, error) {
	proc, manifest, err := launchFlagProvider(ctx, cfg)
	if err != nil {
		return nil, errors.New("featureflags: could not start reviewed provider")
	}
	if !declaresReviewedFlags(manifest) {
		_ = proc.Close()
		return nil, errors.New("featureflags: provider must declare read-only observation and conditional updates")
	}
	return &reviewedProvider{proc: proc}, nil
}

func declaresReviewedFlags(manifest plugin.Manifest) bool {
	inspect, apply := 0, 0
	for _, cap := range manifest.Capabilities {
		if cap.Name != plugin.CapabilityFeatureFlag {
			continue
		}
		for _, tool := range cap.Tools {
			switch tool.Name {
			case plugin.ToolInspectFlag:
				if tool.Mutating {
					return false
				}
				inspect++
			case plugin.ToolApplyReviewedFlag:
				if !tool.Mutating {
					return false
				}
				apply++
			}
		}
	}
	return inspect == 1 && apply == 1
}

func (p *reviewedProvider) Close() error { return p.proc.Close() }

func (p *reviewedProvider) InspectFlag(ctx context.Context, ref plugin.FlagRef) (plugin.FlagSnapshot, error) {
	var snapshot plugin.FlagSnapshot
	if err := p.invoke(ctx, plugin.ToolInspectFlag, ref, &snapshot); err != nil {
		return plugin.FlagSnapshot{}, err
	}
	if err := snapshot.Validate(); err != nil {
		return plugin.FlagSnapshot{}, err
	}
	return snapshot, nil
}

func (p *reviewedProvider) ApplyReviewedFlag(ctx context.Context, update plugin.FlagUpdate) (plugin.FlagUpdateResult, error) {
	var result plugin.FlagUpdateResult
	if err := p.invoke(ctx, plugin.ToolApplyReviewedFlag, update, &result); err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	if err := result.Validate(update.Desired); err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	return result, nil
}

func (p *reviewedProvider) invoke(ctx context.Context, tool string, input, result any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return errors.New("featureflags: could not encode request")
	}
	raw, err := p.proc.Client.Invoke(ctx, plugin.CapabilityFeatureFlag, tool, body)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("featureflags: reviewed provider request failed")
	}
	if json.Unmarshal(raw, result) != nil {
		return errors.New("featureflags: invalid reviewed provider response")
	}
	return nil
}
