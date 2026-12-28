package stack

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Both provenance workflows install warden, and each pins it twice: the
// pull-request check pins the warden-verify action and the release that
// action installs, and the trunk job pins the commit of the install script
// and the release that script installs. A bot that raises only the action ref
// leaves the pull-request check and the trunk attestation on different
// warden releases. All four name one release, and both commits are that
// release's commit, so the pins can only move together.

const wardenRepo = "klarlabs-studio/warden"

// wardenPin is one place a provenance workflow names a warden release.
type wardenPin struct {
	where   string
	version string // without a leading v
	commit  string // empty where the place pins no commit
}

func TestWardenPinsNameOneRelease(t *testing.T) {
	pins := append(provenancePins(t), provenanceMainPins(t)...)
	if len(pins) != 4 {
		t.Fatalf("found %d warden pins, want 4: %+v", len(pins), pins)
	}
	first := pins[0]
	for _, p := range pins[1:] {
		if p.version != first.version {
			t.Errorf("%s names warden %s, but %s names %s: bump every pin together",
				p.where, p.version, first.where, first.version)
		}
	}
	var commit, commitAt string
	for _, p := range pins {
		if p.commit == "" {
			continue
		}
		if commit == "" {
			commit, commitAt = p.commit, p.where
			continue
		}
		if p.commit != commit {
			t.Errorf("%s pins commit %s, but %s pins %s: both are the release's commit",
				p.where, p.commit, commitAt, commit)
		}
	}
}

func provenancePins(t *testing.T) []wardenPin {
	t.Helper()
	raw, wf := loadWorkflow(t, "provenance.yml")
	var pins []wardenPin
	for _, s := range wf.Jobs["verify"].Steps {
		action, ref, ok := strings.Cut(s.Uses, "@")
		if !ok || action != wardenRepo+"/.github/actions/warden-verify" {
			continue
		}
		pins = append(pins, wardenPin{
			where:   "provenance.yml warden-verify ref",
			version: commentVersion(t, raw, regexp.QuoteMeta(s.Uses)),
			commit:  fullCommit(t, "provenance.yml warden-verify ref", ref),
		})
		v, _ := s.With["warden-version"].(string)
		pins = append(pins, wardenPin{
			where:   "provenance.yml warden-version",
			version: releaseVersion(t, "provenance.yml warden-version", v),
		})
	}
	return pins
}

func provenanceMainPins(t *testing.T) []wardenPin {
	t.Helper()
	raw, wf := loadWorkflow(t, "provenance-main.yml")
	var pins []wardenPin
	for _, j := range wf.Jobs {
		for _, s := range j.Steps {
			commit, ok := s.Env["WARDEN_SCRIPT_COMMIT"]
			if !ok {
				continue
			}
			pins = append(pins, wardenPin{
				where:   "provenance-main.yml WARDEN_SCRIPT_COMMIT",
				version: commentVersion(t, raw, `WARDEN_SCRIPT_COMMIT:\s*`+regexp.QuoteMeta(commit)),
				commit:  fullCommit(t, "provenance-main.yml WARDEN_SCRIPT_COMMIT", commit),
			})
			pins = append(pins, wardenPin{
				where:   "provenance-main.yml WARDEN_VERSION",
				version: releaseVersion(t, "provenance-main.yml WARDEN_VERSION", s.Env["WARDEN_VERSION"]),
			})
		}
	}
	return pins
}

func loadWorkflow(t *testing.T, name string) (string, releaseWorkflow) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(moduleRoot(t), ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	var wf releaseWorkflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	return string(raw), wf
}

var releaseTag = regexp.MustCompile(`^v?([0-9]+\.[0-9]+\.[0-9]+)$`)

func releaseVersion(t *testing.T, where, v string) string {
	t.Helper()
	m := releaseTag.FindStringSubmatch(v)
	if m == nil {
		t.Fatalf("%s is %q, want a release such as v0.58.0", where, v)
	}
	return m[1]
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func fullCommit(t *testing.T, where, ref string) string {
	t.Helper()
	if !commitSHA.MatchString(ref) {
		t.Fatalf("%s is %q, want a full commit", where, ref)
	}
	return ref
}

// commentVersion reads the release from the comment that ends the line the
// pattern starts, the "# v0.58.0" a commit pin carries for its reader.
func commentVersion(t *testing.T, raw, pattern string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)` + pattern + `\s*#\s*(\S+)\s*$`)
	m := re.FindStringSubmatch(raw)
	if m == nil {
		t.Fatalf("no release comment after %q", pattern)
	}
	return releaseVersion(t, "the comment after "+pattern, m[1])
}
