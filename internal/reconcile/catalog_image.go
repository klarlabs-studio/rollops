package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/imageupdate"
)

var repositoryPath = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)

func (w *Watcher) advanceCatalogImage(ctx context.Context, r *watched, desired config.DesiredRelease,
	authorizeStatus, authorizeMutation func(config.Target) error) (ImageOutcome, string, error) {
	authorize := func(t config.Target) error {
		if err := authorizeStatus(t); err != nil {
			return err
		}
		return authorizeMutation(t)
	}
	policy := *desired.ImagePolicy
	previous := describeDeclaration(desired)
	proposal, err := w.catalog.deploy.ProposeDesiredImage(ctx, r.spec.CatalogEnvironment, desired, authorize,
		func(repo, version string, current digest.Digest) (deploy.ImageCandidate, error) {
			return w.imageAuto.catalogImageCandidate(ctx, policy, repo, version, current)
		}, w.admissionFor(r))
	switch {
	case errors.Is(err, deploy.ErrDeclarationRefused):
		return ImageOutcomeRefused, "", err
	case err != nil:
		return ImageOutcomeError, "", err
	case proposal.Status == deploy.ImageCurrent:
		return ImageOutcomeCurrent, "", nil
	case proposal.Status == deploy.ImageAwaiting:
		if proposal.AwaitingReason != "" {
			return ImageOutcomeAwaiting, proposal.AwaitingReason, nil
		}
		return ImageOutcomeAwaitingRelease, "", nil
	}
	next := describeDeclaration(proposal.Desired)
	content, err := json.MarshalIndent(proposal.Desired, "", "  ")
	if err != nil {
		return ImageOutcomeError, "", err
	}
	content = append(content, '\n')
	if len(content) > desiredReleaseMaxBytes {
		return ImageOutcomeError, "", errors.New("image automation would exceed the desired release file size limit")
	}
	path := r.spec.Ref.Path
	if err := r.src.RequireTrackedFile(ctx, path); err != nil {
		return ImageOutcomeError, "", err
	}
	msg := "chore(rollops): advance desired release to " + next
	if proposal.DatabaseHooksChanged {
		msg += " (database hooks change)"
	}
	if policy.Writeback != config.WritebackPush {
		head := "rollops/release/" + digest.Of([]byte(r.src.Branch() + "\x00" + path)).String()[7:31]
		body := "Advance the v1 GitOps declaration from `" + previous + "` to `" + next + "`. Rollops will reconcile the release after the tracked branch includes this change."
		if proposal.Verdict != "" {
			body += "\n\nAdmitted by verification: " + proposal.Verdict + ". Rollops registers the release from Git when this change is merged; until then the catalog is unchanged."
		}
		outcome, err := proposeGitUpdate(ctx, r.src, path, head, content, msg, body, policy.AutoMerge())
		if err != nil {
			return ImageOutcomeError, "", errors.New("image automation could not publish the desired release proposal")
		}
		return outcome, "", nil
	}
	if _, _, err := r.src.CommitFile(ctx, path, content, msg); err != nil {
		return ImageOutcomeError, "", errors.New("image automation could not commit desired release")
	}
	if err := r.src.Push(ctx); err != nil {
		return ImageOutcomeError, "", errors.New("image automation could not push desired release")
	}
	return ImageOutcomeBumped, "", nil
}

// describeDeclaration names what a declaration points at, for commit messages
// and proposals: its declared content, or its catalog release ID.
func describeDeclaration(desired config.DesiredRelease) string {
	if desired.Release == nil {
		return string(desired.ReleaseID)
	}
	described := desired.Release.Version
	if len(desired.Release.Artifacts) > 0 {
		described += " (" + desired.Release.Artifacts[0].Locator + ")"
	}
	return described
}

func (ia ImageAuto) catalogImageCandidate(ctx context.Context, policy config.DesiredReleaseImagePolicy, repo, version string, current digest.Digest) (deploy.ImageCandidate, error) {
	host, path, _ := strings.Cut(repo, "/")
	if !repositoryPath.MatchString(path) || !slices.Contains(ia.Registries, host) || registryAllowed(repo, policy.AllowedRegistries) != nil {
		return deploy.ImageCandidate{}, errors.New("image automation registry is outside the configured scope")
	}
	scanner := ia.Scanner
	if scanner == nil {
		return deploy.ImageCandidate{}, errors.New("image automation scanner is unavailable")
	}
	tag := policy.Tag
	if policy.Mode != "digest" {
		if !config.IsStableImageVersion(version) {
			return deploy.ImageCandidate{}, errors.New("semantic image automation requires a stable release version")
		}
		tags, err := scanner.Tags(ctx, repo)
		if err != nil {
			return deploy.ImageCandidate{}, errors.New("image automation could not list registry tags")
		}
		tags = slices.DeleteFunc(slices.Clone(tags), func(tag string) bool { return !config.IsStableImageVersion(tag) })
		slices.Sort(tags)
		var ok bool
		tag, ok = imageupdate.SelectTag(version, tags, policy.Mode, policy.Pattern)
		if !ok {
			return deploy.ImageCandidate{}, nil
		}
	}
	raw, err := scanner.Digest(ctx, repo+":"+tag)
	if err != nil {
		return deploy.ImageCandidate{}, errors.New("image automation could not resolve the registry tag")
	}
	resolved, err := digest.Parse(raw)
	if err != nil {
		return deploy.ImageCandidate{}, errors.New("image automation received an invalid registry digest")
	}
	if resolved == current {
		return deploy.ImageCandidate{}, nil
	}
	candidate := deploy.ImageCandidate{Digest: resolved}
	if policy.Mode != "digest" {
		candidate.Version = tag
	}
	return candidate, nil
}
