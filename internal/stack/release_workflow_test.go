package stack

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The release run is what makes a rollopsd image trustworthy (#381): it is
// signed and carries signed provenance, both by the release workflow's own
// keyless identity, in the one format admission reads. These tests pin the
// shape of that run, because a release workflow is only ever exercised by a
// real tag, which is the worst moment to find a mistake.

const (
	releaseImage  = "ghcr.io/klarlabs-studio/rollopsd"
	releaseIssuer = "https://token.actions.githubusercontent.com"
	// The signer identity for the tag being released, spelled with the
	// expression the workflow sees.
	releaseIdentity = "https://github.com/${GITHUB_REPOSITORY}/.github/workflows/release.yml@${GITHUB_REF}"
)

type releaseWorkflow struct {
	On          map[string]any        `yaml:"on"`
	Permissions *map[string]string    `yaml:"permissions"`
	Concurrency map[string]any        `yaml:"concurrency"`
	Env         map[string]string     `yaml:"env"`
	Jobs        map[string]releaseJob `yaml:"jobs"`
}

type releaseJob struct {
	Needs       any               `yaml:"needs"`
	If          string            `yaml:"if"`
	Permissions map[string]string `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	Steps       []releaseStep     `yaml:"steps"`
}

type releaseStep struct {
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]any    `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

func (j releaseJob) needs() []string {
	switch n := j.Needs.(type) {
	case string:
		return []string{n}
	case []any:
		var out []string
		for _, v := range n {
			s, _ := v.(string)
			out = append(out, s)
		}
		return out
	}
	return nil
}

func (j releaseJob) script() string {
	var b strings.Builder
	for _, s := range j.Steps {
		b.WriteString(s.Run)
		b.WriteString("\n")
	}
	return b.String()
}

func loadReleaseWorkflow(t *testing.T) releaseWorkflow {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(moduleRoot(t), ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf releaseWorkflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	return wf
}

func job(t *testing.T, wf releaseWorkflow, name string) releaseJob {
	t.Helper()
	j, ok := wf.Jobs[name]
	if !ok {
		t.Fatalf("release.yml has no job %q", name)
	}
	return j
}

func TestReleaseWorkflowGrantsNothingAtTheTopLevel(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	if wf.Permissions == nil || len(*wf.Permissions) != 0 {
		t.Fatalf("top-level permissions = %v, want {} so every job names what it needs", wf.Permissions)
	}
	if group, _ := wf.Concurrency["group"].(string); !strings.Contains(group, "github.ref") || wf.Concurrency["cancel-in-progress"] != false {
		t.Fatalf("concurrency = %v, want one uncancelled run per tag", wf.Concurrency)
	}
}

// An OIDC token can sign as our release. Only the two jobs that sign may
// request one, and neither may run npm: an install script in a job with
// id-token could ask for a token and sign whatever it likes.
func TestOnlyTheSigningJobsCanRequestAnOIDCToken(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	var signing []string
	for name, j := range wf.Jobs {
		if j.Permissions == nil {
			t.Errorf("job %s names no permissions; with an empty top level it must say what it needs", name)
		}
		if j.Permissions["id-token"] == "write" {
			signing = append(signing, name)
		}
		if strings.Contains(j.script(), "npm") && j.Permissions["id-token"] != "" {
			t.Errorf("job %s runs npm and may request an OIDC token", name)
		}
	}
	slices.Sort(signing)
	if !slices.Equal(signing, []string{"goreleaser", "sign"}) {
		t.Fatalf("jobs with id-token: write = %v, want [goreleaser sign]", signing)
	}
	if strings.Contains(job(t, wf, "goreleaser").script(), "npm") {
		t.Fatal("the goreleaser job runs npm")
	}
	ui := job(t, wf, "ui-bundle")
	if !strings.Contains(ui.script(), "npm ci") || len(ui.Permissions) != 1 || ui.Permissions["contents"] != "read" {
		t.Fatalf("ui-bundle job: permissions %v; want the UI-bundle check with contents: read only", ui.Permissions)
	}
	if !slices.Contains(job(t, wf, "goreleaser").needs(), "ui-bundle") {
		t.Fatal("goreleaser does not wait for the UI-bundle check")
	}
}

// Every action is pinned to a commit: a moved tag must not change what runs
// with the power to sign our release.
func TestReleaseActionsArePinnedToCommits(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	pinned := regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
	for name, j := range wf.Jobs {
		for _, s := range j.Steps {
			if s.Uses != "" && !pinned.MatchString(s.Uses) {
				t.Errorf("job %s uses %q, not pinned to a 40-hex commit", name, s.Uses)
			}
		}
	}
}

// The image job pushes the version tag only; :latest moves after the
// signature and provenance verified, so an unsigned image is never served
// as latest. Its index digest is the job's output.
func TestTheImageJobNeverMovesLatest(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	image := job(t, wf, "image")
	if image.Permissions["id-token"] != "" {
		t.Fatal("the image job may request an OIDC token")
	}
	if got := image.Outputs["digest"]; !strings.Contains(got, "steps.build.outputs.digest") {
		t.Fatalf("image job output digest = %q, want the build step's index digest", got)
	}
	var build *releaseStep
	for i, s := range image.Steps {
		if s.ID == "build" {
			build = &image.Steps[i]
		}
		with := strings.ReplaceAll(strings.ToLower(yamlString(s.With)), "latest=false", "")
		if strings.Contains(s.Run, "latest") || strings.Contains(with, "latest") {
			t.Errorf("image job step %q touches latest", s.Name+s.ID)
		}
	}
	if build == nil || !strings.HasPrefix(build.Uses, "docker/build-push-action@") || build.With["push"] != true {
		t.Fatalf("image job has no pushing build step with id build")
	}
}

// The sign job signs and attests the digest the image job output, never a
// tag, by the release workflow's keyless identity, and verifies both the way
// admission and a stranger would before the run can succeed.
func TestTheSignJobSignsAndVerifiesTheBuiltDigest(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	sign := job(t, wf, "sign")
	if !slices.Contains(sign.needs(), "image") {
		t.Fatal("sign does not need image")
	}
	want := map[string]string{"contents": "read", "packages": "write", "id-token": "write"}
	if len(sign.Permissions) != len(want) {
		t.Fatalf("sign permissions = %v, want %v", sign.Permissions, want)
	}
	for k, v := range want {
		if sign.Permissions[k] != v {
			t.Fatalf("sign permissions = %v, want %v", sign.Permissions, want)
		}
	}
	digestRef := `"` + releaseImage + `@${DIGEST}"`
	var envDigest bool
	for _, s := range sign.Steps {
		if strings.Contains(s.Run, "${{") {
			t.Errorf("sign step %q expands an expression inside its script; pass it through env", s.Name)
		}
		if d, ok := s.Env["DIGEST"]; ok {
			if !strings.Contains(d, "needs.image.outputs.digest") {
				t.Errorf("sign step %q takes DIGEST from %q, want needs.image.outputs.digest", s.Name, d)
			}
			envDigest = true
		}
	}
	if !envDigest {
		t.Fatal("no sign step takes the digest from the image job")
	}
	script := sign.script()
	for _, cmd := range []string{
		"cosign sign --yes " + digestRef,
		"cosign attest --yes --type slsaprovenance1 --predicate predicate.json " + digestRef,
		"cosign verify " + digestRef,
		"cosign verify-attestation --type https://slsa.dev/provenance/v1 " + digestRef,
	} {
		if !strings.Contains(script, cmd) {
			t.Errorf("sign job lacks %q", cmd)
		}
	}
	tagged := regexp.MustCompile(`cosign [a-z-]+ [^\n]*` + regexp.QuoteMeta(releaseImage) + `:`)
	if m := tagged.FindString(script); m != "" {
		t.Errorf("sign job addresses the image by tag: %q", m)
	}
	if strings.Count(script, `--certificate-identity "`+releaseIdentity+`"`) < 2 ||
		strings.Count(script, `--certificate-oidc-issuer "`+releaseIssuer+`"`) < 2 {
		t.Error("sign job does not verify signature and provenance with this tag's exact identity and issuer")
	}
	for _, field := range []string{"gitCommit", "builder", "resolvedDependencies", "GITHUB_SHA"} {
		if !strings.Contains(script, field) {
			t.Errorf("sign job's provenance or its check does not mention %s", field)
		}
	}
}

// :latest moves only after the sign job verified, by digest, and never for a
// pre-release.
func TestLatestMovesOnlyAfterVerification(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	latest := job(t, wf, "latest")
	if !slices.Contains(latest.needs(), "sign") || !slices.Contains(latest.needs(), "image") {
		t.Fatalf("latest needs %v, want sign and image", latest.needs())
	}
	if latest.Permissions["id-token"] != "" || latest.Permissions["packages"] != "write" {
		t.Fatalf("latest permissions = %v", latest.Permissions)
	}
	if !strings.Contains(latest.If, "contains(github.ref_name, '-')") {
		t.Fatalf("latest if = %q, want it skipped for pre-releases", latest.If)
	}
	script := latest.script()
	if !strings.Contains(script, "docker buildx imagetools create --tag "+releaseImage+`:latest "`+releaseImage+`@${DIGEST}"`) {
		t.Fatalf("latest job does not point latest at the verified digest:\n%s", script)
	}
	for name, j := range wf.Jobs {
		if name != "latest" && strings.Contains(j.script(), ":latest") {
			t.Errorf("job %s also moves latest", name)
		}
	}
}

// The binaries: goreleaser signs the checksum manifest keyless, and the
// release job checks that signature against the tag's identity.
func TestTheChecksumManifestIsSignedAndVerified(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleRoot(t), ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Signs []struct {
			Cmd       string   `yaml:"cmd"`
			Signature string   `yaml:"signature"`
			Args      []string `yaml:"args"`
			Artifacts string   `yaml:"artifacts"`
		} `yaml:"signs"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Signs) != 1 || cfg.Signs[0].Cmd != "cosign" || cfg.Signs[0].Artifacts != "checksum" ||
		!slices.Contains(cfg.Signs[0].Args, "sign-blob") || !slices.Contains(cfg.Signs[0].Args, "--bundle=${signature}") {
		t.Fatalf("goreleaser signs = %+v, want one keyless cosign sign-blob bundle over the checksum manifest", cfg.Signs)
	}
	script := job(t, loadReleaseWorkflow(t), "goreleaser").script()
	if !strings.Contains(script, "cosign verify-blob") || !strings.Contains(script, `--certificate-identity "`+releaseIdentity+`"`) {
		t.Fatal("the goreleaser job does not verify the checksum signature against the tag's identity")
	}
}

func yamlString(v any) string {
	b, _ := yaml.Marshal(v)
	return string(b)
}

// A job that can sign must build only from what it pins: goreleaser at the
// exact version the release was tested with, and no Go build cache, which
// another run could have written and which would be compiled into a signed
// release.
func TestTheSigningJobsBuildFromPinnedInputsOnly(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	exact := regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	var goreleaser bool
	for name, j := range wf.Jobs {
		for _, s := range j.Steps {
			switch {
			case strings.HasPrefix(s.Uses, "actions/setup-go@"):
				if s.With["cache"] != false {
					t.Errorf("job %s sets up Go with cache %v, want cache: false", name, s.With["cache"])
				}
			case strings.HasPrefix(s.Uses, "actions/cache@"):
				t.Errorf("job %s restores a cache", name)
			case strings.HasPrefix(s.Uses, "goreleaser/goreleaser-action@"):
				goreleaser = true
				if v, _ := s.With["version"].(string); !exact.MatchString(v) {
					t.Errorf("goreleaser version %q floats; pin the exact tested version", v)
				}
			}
		}
	}
	if !goreleaser {
		t.Fatal("no goreleaser step")
	}
}

// The latest job's decision step, run as written with a stand-in git: an
// older line's patch tag (v1.4.2 after v1.5.0) must not move latest back.
func TestLatestMovesOnlyForTheHighestStableTag(t *testing.T) {
	latest := job(t, loadReleaseWorkflow(t), "latest")
	var decide, move releaseStep
	for _, s := range latest.Steps {
		switch s.ID {
		case "highest":
			decide = s
		case "move":
			move = s
		}
	}
	if decide.Run == "" || move.Run == "" || move.If != "steps.highest.outputs.move == 'true'" {
		t.Fatalf("latest job: want a step id highest that decides and a step id move guarded by it (if %q)", move.If)
	}
	tags := "aaaa\trefs/tags/v1.3.0\nbbbb\trefs/tags/v1.4.2\ncccc\trefs/tags/v1.5.0\ndddd\trefs/tags/v1.6.0-rc.1\neeee\trefs/tags/v1.10.0-beta\n"
	for _, tc := range []struct {
		tag  string
		move bool
	}{
		{"v1.5.0", true},
		{"v1.4.2", false},
		{"v1.3.0", false},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			bin := t.TempDir()
			listing := filepath.Join(bin, "tags")
			if err := os.WriteFile(listing, []byte(tags), 0o600); err != nil {
				t.Fatal(err)
			}
			fake := "#!/bin/sh\n[ \"$1\" = ls-remote ] || exit 9\ncat " + listing + "\n"
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(bin, "output")
			env := runnerEnv(contractCommit)
			env["GITHUB_REF_NAME"] = tc.tag
			env["GITHUB_OUTPUT"] = output
			if out, err := runStep(t, t.TempDir(), decide, env, bin); err != nil {
				t.Fatalf("decision step: %v\n%s", err, out)
			}
			got, _ := os.ReadFile(output)
			if want := fmt.Sprintf("move=%t", tc.move); !strings.Contains(string(got), want) {
				t.Fatalf("tag %s: output %q, want %s", tc.tag, got, want)
			}
		})
	}
}
