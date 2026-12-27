package stack

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// After a tag, a person checks the published release before it is pinned:
// signature, provenance, binaries, SBOMs, the release notes, and the
// negative checks that must fail. scripts/verify-release.sh runs that list
// read-only, and fails when any check fails. These tests cover what it does
// without the network: its arguments and its tools.

const verifyReleaseScript = "scripts/verify-release.sh"

func verifyRelease(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("/bin/bash", append([]string{filepath.Join(moduleRoot(t), verifyReleaseScript)}, args...)...)
	cmd.Env = env
	cmd.Dir = t.TempDir()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, out.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), out.String()
	default:
		t.Fatalf("running %s: %v", verifyReleaseScript, err)
		return -1, ""
	}
}

func TestVerifyReleaseNeedsOneReleaseTag(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "no tag"},
		{name: "not a version", args: []string{"main"}},
		{name: "a short version", args: []string{"v1.6"}},
		{name: "an injected option", args: []string{"--help"}},
		{name: "two tags", args: []string{"v1.6.0", "v1.5.0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, out := verifyRelease(t, os.Environ(), tt.args...)
			if code != 2 || !strings.Contains(out, "usage: scripts/verify-release.sh <tag>") {
				t.Fatalf("exit %d, output %q; want exit 2 and the usage", code, out)
			}
		})
	}
}

// A missing tool fails before any check, and names the tool: a check that
// cannot run must never read as passed.
func TestVerifyReleaseFailsWithoutItsTools(t *testing.T) {
	code, out := verifyRelease(t, []string{"PATH=" + t.TempDir()}, "v1.6.0")
	if code != 1 {
		t.Fatalf("exit %d without any tool, want 1; output %q", code, out)
	}
	for _, tool := range []string{"cosign", "syft", "gh", "docker", "jq", "git"} {
		if !strings.Contains(out, tool) {
			t.Errorf("the output does not name the missing %s: %q", tool, out)
		}
	}
}

func TestTheReleaseChecklistRunsTheVerifyScript(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleRoot(t), "docs", "release-checklist.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(raw), "## After Tagging")
	if !ok || !strings.Contains(after, `scripts/verify-release.sh "$TAG"`) {
		t.Fatal(`docs/release-checklist.md does not run scripts/verify-release.sh "$TAG" after tagging`)
	}
}

// verifyReleaseFunctions runs a bash snippet with the script's judging
// functions loaded, and none of its checks run.
func verifyReleaseFunctions(t *testing.T, snippet string) string {
	t.Helper()
	script := filepath.Join(moduleRoot(t), verifyReleaseScript)
	cmd := exec.Command("/bin/bash", "-c", `. "$0" && `+snippet+` && echo "passed=$passed failed=$failed"`, script)
	cmd.Env = append(os.Environ(), "VERIFY_RELEASE_FUNCTIONS_ONLY=1")
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("snippet failed: %v\n%s", err, out)
	}
	return string(out)
}

// A negative check proves something only when cosign refuses for the reason
// the check is about. A dropped connection or a missing login is a failure to
// judge, never a pass.
func TestANegativeCheckPassesOnlyForTheExpectedRefusal(t *testing.T) {
	const want = `expected SAN value "https://example.test/release.yml@refs/tags/v1.5.0"`
	for _, tt := range []struct {
		name, stderr, status, verdict string
	}{
		{name: "refused for another identity",
			stderr: `no matching attestations: failed to verify certificate identity: no matching CertificateIdentity found, last error: expected SAN value "https://example.test/release.yml@refs/tags/v1.5.0", got "https://example.test/release.yml@refs/tags/v1.6.0"`,
			status: "1", verdict: "PASS"},
		{name: "refused for yet another identity",
			stderr: `no matching CertificateIdentity found, last error: expected SAN value "https://example.test/release.yml@refs/tags/v1.4.0", got "x"`,
			status: "1", verdict: "FAIL  x could not be judged"},
		{name: "an unreachable registry",
			stderr: `Get "https://ghcr.io/v2/": dial tcp: lookup ghcr.io: no such host`,
			status: "1", verdict: "FAIL  x could not be judged"},
		{name: "a missing login", stderr: `UNAUTHORIZED: authentication required`, status: "1", verdict: "FAIL  x could not be judged"},
		{name: "the check passes", stderr: "", status: "0", verdict: "FAIL  x (passed, must fail)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := verifyReleaseFunctions(t, fmt.Sprintf(`fake() { printf '%%s\n' %q >&2; return %s; }; refused x %q fake`, tt.stderr, tt.status, want))
			if !strings.Contains(out, tt.verdict) {
				t.Fatalf("output %q, want %q", out, tt.verdict)
			}
			if passes := strings.Contains(out, "passed=1 failed=0"); passes != (tt.verdict == "PASS") {
				t.Fatalf("counted wrongly: %q", out)
			}
		})
	}
}

// The downloaded binary runs only after checksums.txt's signature and the
// checksums both passed. Otherwise it is not run, and that counts as failed.
func TestTheBinaryRunsOnlyAfterItsChecksumsAndSignaturePassed(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "pkg", "rollops")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch "+marker+"\necho 'rollops v1.6.0 (abc)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "rollops.tar.gz")
	if out, err := exec.Command("tar", "-czf", archive, "-C", filepath.Join(dir, "pkg"), "rollops").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v %s", err, out)
	}
	for _, tt := range []struct {
		name, signed, matched, verdict, count string
		runs                                  bool
	}{
		{name: "both passed", signed: "yes", matched: "yes", verdict: "PASS", count: "passed=1 failed=0", runs: true},
		{name: "signature failed", signed: "no", matched: "yes", verdict: "SKIP", count: "passed=0 failed=1"},
		{name: "checksums failed", signed: "yes", matched: "no", verdict: "SKIP", count: "passed=0 failed=1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_ = os.Remove(marker)
			out := verifyReleaseFunctions(t, fmt.Sprintf(`TAG=v1.6.0; binary_version %s %s %q test_os_arch`, tt.signed, tt.matched, archive))
			if !strings.Contains(out, tt.verdict) || !strings.Contains(out, tt.count) {
				t.Fatalf("output %q, want %s and %s", out, tt.verdict, tt.count)
			}
			if _, err := os.Stat(marker); (err == nil) != tt.runs {
				t.Fatalf("the binary ran: %v, want %v", err == nil, tt.runs)
			}
		})
	}
}
