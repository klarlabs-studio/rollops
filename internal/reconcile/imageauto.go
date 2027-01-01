package reconcile

import (
	"context"
	"fmt"

	"go.klarlabs.de/rollops/internal/git"
	"go.klarlabs.de/rollops/internal/imageupdate"
)

// TagLister resolves image tags and their immutable digests.
type TagLister interface {
	Tags(ctx context.Context, image string) ([]string, error)
	Digest(ctx context.Context, image string) (string, error)
}

// ImageOutcome describes whether a Git declaration was advanced or awaits input.
type ImageOutcome string

const (
	ImageOutcomeCurrent         ImageOutcome = "current"
	ImageOutcomeBumped          ImageOutcome = "bumped"
	ImageOutcomeProposed        ImageOutcome = "proposed"
	ImageOutcomePending         ImageOutcome = "pending"
	ImageOutcomeError           ImageOutcome = "error"
	ImageOutcomeAwaitingRelease ImageOutcome = "awaiting-release"
	// ImageOutcomeAwaiting reports why an image update needs a person.
	ImageOutcomeAwaiting ImageOutcome = "awaiting"
	// ImageOutcomeRefused reports a newer image that failed admission (ADR-0010).
	ImageOutcomeRefused ImageOutcome = "refused"
)

// ImageAuto checks approved registries and writes immutable release IDs to Git.
type ImageAuto struct {
	Scanner    TagLister
	Registries []string
}

// proposeGitUpdate ensures the proposal without restarting CI on an unchanged
// branch. A previous failure to create the PR is recoverable on the next poll.
// autoMerge arms GitHub auto-merge on the PR; without it the PR waits for a
// person to merge it (imagePolicy.merge manual, #369).
func proposeGitUpdate(ctx context.Context, src *git.Source, path, head string, content []byte, title, body string, autoMerge bool) (ImageOutcome, error) {
	outcome := ImageOutcomePending
	if !src.RemoteFileMatches(ctx, head, path, content) {
		committed, err := src.CommitFileOnBranch(ctx, head, path, content, title)
		if err != nil {
			return ImageOutcomeError, fmt.Errorf("imageauto: pr commit: %w", err)
		}
		if committed {
			if err := src.PushBranch(ctx, head); err != nil {
				return ImageOutcomeError, fmt.Errorf("imageauto: pr push: %w", err)
			}
			outcome = ImageOutcomeProposed
		}
	}
	if _, _, err := src.OpenPullRequest(ctx, head, src.Branch(), title, body, autoMerge); err != nil {
		return ImageOutcomeError, fmt.Errorf("imageauto: open pr: %w", err)
	}
	return outcome, nil
}

// registryAllowed enforces the optional per-config registry allowlist. An empty
// list means no restriction. The image ref's registry host (via
// imageupdate.ParseRef) must exactly match one of the allowed hosts.
func registryAllowed(image string, allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	host, _ := imageupdate.ParseRef(image)
	for _, a := range allowed {
		if host == a {
			return nil
		}
	}
	return fmt.Errorf("imageauto: image registry %q is not in allowedRegistries %v", host, allowed)
}
