package stack

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The release notes are the tag's CHANGELOG section (#432), not goreleaser's
// commit list: the release run takes the section itself, and a tag without
// one fails before anything is published.

const releaseNotesScript = "scripts/release-notes.sh"

const changelogFixture = `# Changelog

## Unreleased

Added:

- Something not released yet.

## v1.6.0 - Hooks run once

Released 2026-12-27.

Upgrade notes:

- A note.

## v1.6.01 - Not the same tag

Released 2026-12-28.

## v1.5.1

## v1.5.0 - A canary

Released 2026-12-26.

Fixed:

- The last section runs to the end of the file.
`

func releaseNotes(t *testing.T, tag, changelog string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "CHANGELOG.md")
	if err := os.WriteFile(path, []byte(changelog), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	cmd := exec.Command("bash", filepath.Join(moduleRoot(t), releaseNotesScript), tag, path)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	if err != nil && stderr.Len() == 0 {
		t.Errorf("%s %s failed without saying why", releaseNotesScript, tag)
	}
	return out.String(), err
}

func TestReleaseNotesAreTheTagsChangelogSection(t *testing.T) {
	for _, tc := range []struct {
		tag, want string
	}{
		{"v1.6.0", "Released 2026-12-27.\n\nUpgrade notes:\n\n- A note.\n"},
		{"v1.6.01", "Released 2026-12-28.\n"},
		{"v1.5.0", "Released 2026-12-26.\n\nFixed:\n\n- The last section runs to the end of the file.\n"},
	} {
		got, err := releaseNotes(t, tc.tag, changelogFixture)
		if err != nil || got != tc.want {
			t.Errorf("notes for %s = %q (%v), want %q", tc.tag, got, err, tc.want)
		}
	}
}

func TestATagWithoutAChangelogSectionHasNoReleaseNotes(t *testing.T) {
	for _, tag := range []string{"v9.9.9", "v1.5.1", "Unreleased", "v1.6", ""} {
		if got, err := releaseNotes(t, tag, changelogFixture); err == nil || got != "" {
			t.Errorf("notes for %q = %q (%v), want a failure and no notes", tag, got, err)
		}
	}
}

// The real CHANGELOG yields the notes of the latest release.
func TestTheChangelogHasNotesForTheLatestRelease(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(moduleRoot(t), "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := releaseNotes(t, "v1.6.0", string(data))
	if err != nil || !strings.HasPrefix(got, "Released 2026-12-27.\n") || strings.Contains(got, "## ") {
		t.Fatalf("notes for v1.6.0 = %q (%v), want its section only", got, err)
	}
}

func TestTheReleaseRunPublishesTheChangelogSection(t *testing.T) {
	steps := loadReleaseWorkflow(t).Jobs["goreleaser"].Steps
	notes := slices.IndexFunc(steps, func(s releaseStep) bool {
		return strings.Contains(s.Run, releaseNotesScript+` "${GITHUB_REF_NAME}"`)
	})
	release := slices.IndexFunc(steps, func(s releaseStep) bool { return strings.HasPrefix(s.Uses, "goreleaser/goreleaser-action@") })
	if notes < 0 || release < 0 || notes > release {
		t.Fatalf("the notes step (%d) must run %s for the tag before goreleaser (%d)", notes, releaseNotesScript, release)
	}
	// Outside the checkout: goreleaser refuses a tree with an untracked file,
	// and notes written into it would stop the release run.
	const notesFile = "${{ runner.temp }}/release-notes.md"
	if !strings.Contains(steps[notes].Run, "set -euo pipefail") || !strings.Contains(steps[notes].Run, `> "${RUNNER_TEMP}/release-notes.md"`) {
		t.Fatalf("the notes step must fail on a missing section and write the notes to $RUNNER_TEMP:\n%s", steps[notes].Run)
	}
	args, _ := steps[release].With["args"].(string)
	if !strings.Contains(args, "--release-notes "+notesFile) {
		t.Fatalf("goreleaser args %q do not publish %s", args, notesFile)
	}
	if strings.Contains(args, "--release-notes release-notes.md") {
		t.Fatalf("goreleaser args %q read the notes from the checkout", args)
	}
}
