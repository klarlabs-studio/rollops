package flagconformance

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/pkg/plugin"
)

type reviewedReceipt struct {
	intent   plugin.FlagUpdate
	snapshot plugin.FlagSnapshot
}

type reviewedBackend struct {
	mu       sync.Mutex
	revision int
	current  plugin.FlagValue
	receipts map[string]reviewedReceipt
}

type fixtureFlagProvider struct{ backend *reviewedBackend }

func (p fixtureFlagProvider) InspectFlag(ctx context.Context, _ plugin.FlagRef) (plugin.FlagSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return plugin.FlagSnapshot{}, err
	}
	p.backend.mu.Lock()
	defer p.backend.mu.Unlock()
	return p.snapshot(), nil
}

func (p fixtureFlagProvider) snapshot() plugin.FlagSnapshot {
	return plugin.FlagSnapshot{Revision: digest.Of(fmt.Appendf(nil, "%d", p.backend.revision)).String(), Value: p.backend.current}
}

func (p fixtureFlagProvider) ApplyReviewedFlag(ctx context.Context, update plugin.FlagUpdate) (plugin.FlagUpdateResult, error) {
	if err := ctx.Err(); err != nil {
		return plugin.FlagUpdateResult{}, err
	}
	p.backend.mu.Lock()
	defer p.backend.mu.Unlock()
	if receipt, ok := p.backend.receipts[update.Key]; ok {
		if receipt.intent != update {
			return plugin.FlagUpdateResult{Conflict: true}, nil
		}
		return plugin.FlagUpdateResult{Snapshot: &receipt.snapshot}, nil
	}
	if update.ExpectedRevision != p.snapshot().Revision {
		return plugin.FlagUpdateResult{Conflict: true}, nil
	}
	p.backend.current = update.Desired
	p.backend.revision++
	now := p.snapshot()
	p.backend.receipts[update.Key] = reviewedReceipt{intent: update, snapshot: now}
	return plugin.FlagUpdateResult{Snapshot: &now}, nil
}

func TestReviewedProviderConformance(t *testing.T) {
	RunReviewed(t, func(t *testing.T) ReviewedFactory {
		backend := &reviewedBackend{current: plugin.FlagValue{Percentage: 10}, receipts: make(map[string]reviewedReceipt)}
		return func(t *testing.T) plugin.ReviewedFlagProvider {
			return fixtureFlagProvider{backend}
		}
	}, plugin.FlagRef{Flag: "checkout", Environment: "production"})
}
