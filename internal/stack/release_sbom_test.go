package stack

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// SBOMs for the release (#414). Each release archive carries an SBOM that
// the signed checksum manifest covers, and each platform image of the
// rollopsd index carries a signed CycloneDX attestation on its own digest,
// by the same identity as the provenance; the index itself stays signed as
// before. The run fails when an SBOM is missing or does not verify. The
// tests run the workflow's steps as written, with stand-ins for docker,
// syft and cosign.

const (
	sbomIndexDigest = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	sbomAMD64Digest = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sbomARM64Digest = "sha256:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func releaseStepNamed(t *testing.T, jobName, name string) releaseStep {
	t.Helper()
	for _, s := range job(t, loadReleaseWorkflow(t), jobName).Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("the %s job has no step %q", jobName, name)
	return releaseStep{}
}

func writeStandIn(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// syft runs in two jobs that can sign. It is pinned once, by version and by
// the sha256 of the release archive, and both jobs install it the same way.
func TestSyftIsPinnedOnceByVersionAndChecksum(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(wf.Env["SYFT_VERSION"]) {
		t.Errorf("workflow env SYFT_VERSION = %q, want an exact version", wf.Env["SYFT_VERSION"])
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(wf.Env["SYFT_SHA256"]) {
		t.Errorf("workflow env SYFT_SHA256 = %q, want the archive's sha256", wf.Env["SYFT_SHA256"])
	}
	for _, name := range []string{"goreleaser", "sign"} {
		install := releaseStepNamed(t, name, "Install syft (pinned, sha256-checked)")
		for _, must := range []string{
			"syft_${SYFT_VERSION}_linux_amd64.tar.gz",
			`echo "${SYFT_SHA256}  `,
			"sha256sum -c -",
		} {
			if !strings.Contains(install.Run, must) {
				t.Errorf("job %s installs syft without %q", name, must)
			}
		}
		if strings.Contains(install.Run, "install.sh") || strings.Contains(install.Uses, "sbom-action") {
			t.Errorf("job %s installs syft through an unpinned installer", name)
		}
	}
}

func TestEveryArchiveGetsAnSBOM(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleRoot(t), ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		SBOMs []struct {
			Artifacts string   `yaml:"artifacts"`
			Args      []string `yaml:"args"`
		} `yaml:"sboms"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.SBOMs) != 1 || cfg.SBOMs[0].Artifacts != "archive" {
		t.Fatalf("goreleaser sboms = %+v, want one entry for the archives", cfg.SBOMs)
	}
	// goreleaser's default is SPDX; a release uses one format, the
	// CycloneDX the image attestations carry.
	args := strings.Join(cfg.SBOMs[0].Args, " ")
	if !strings.Contains(args, "cyclonedx-json=$document") {
		t.Fatalf("goreleaser sbom args = %q, want CycloneDX JSON written to $document", args)
	}
}

// The goreleaser job checks the published, signed manifest: every archive
// it names has an SBOM it names too.
func TestTheReleaseRunRefusesAnArchiveWithoutAnSBOM(t *testing.T) {
	check := releaseStepNamed(t, "goreleaser", "Every archive has an SBOM the signed checksums cover")
	sum := strings.Repeat("0", 64)
	for _, tc := range []struct {
		name    string
		files   []string
		wantErr bool
	}{
		{"each archive with its SBOM", []string{
			"rollops_v1.5.0_linux_amd64.tar.gz", "rollops_v1.5.0_linux_amd64.tar.gz.sbom.json",
			"rollops_v1.5.0_darwin_arm64.tar.gz", "rollops_v1.5.0_darwin_arm64.tar.gz.sbom.json",
		}, false},
		{"one SBOM missing", []string{
			"rollops_v1.5.0_linux_amd64.tar.gz", "rollops_v1.5.0_linux_amd64.tar.gz.sbom.json",
			"rollops_v1.5.0_darwin_arm64.tar.gz",
		}, true},
		{"no archive at all", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "verify"), 0o755); err != nil {
				t.Fatal(err)
			}
			var manifest strings.Builder
			for _, f := range tc.files {
				manifest.WriteString(sum + "  " + f + "\n")
			}
			if err := os.WriteFile(filepath.Join(dir, "verify", "checksums.txt"), []byte(manifest.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runStep(t, dir, check, nil, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("step error = %v, want error %v\n%s", err, tc.wantErr, out)
			}
		})
	}
}

// The index digest the image job built resolves to exactly one image per
// platform; attestation manifests in the index are not platform images.
func TestTheSignJobFindsEachPlatformImage(t *testing.T) {
	find := releaseStepNamed(t, "sign", "Find the platform images")
	entry := func(digest, os, arch string) map[string]any {
		return map[string]any{"digest": digest, "platform": map[string]string{"os": os, "architecture": arch}}
	}
	for _, tc := range []struct {
		name      string
		manifests []map[string]any
		wantErr   bool
	}{
		{"both platforms and attestation manifests", []map[string]any{
			entry(sbomAMD64Digest, "linux", "amd64"),
			entry(sbomARM64Digest, "linux", "arm64"),
			entry("sha256:"+strings.Repeat("c", 64), "unknown", "unknown"),
		}, false},
		{"arm64 missing", []map[string]any{entry(sbomAMD64Digest, "linux", "amd64")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, dir := t.TempDir(), t.TempDir()
			index, _ := json.Marshal(map[string]any{"manifests": tc.manifests})
			indexFile := filepath.Join(bin, "index.json")
			if err := os.WriteFile(indexFile, index, 0o600); err != nil {
				t.Fatal(err)
			}
			writeStandIn(t, bin, "docker", `case "$*" in
  "buildx imagetools inspect --raw ghcr.io/klarlabs-studio/rollopsd@`+sbomIndexDigest+`") cat `+indexFile+` ;;
  *) echo "unexpected docker $*" >&2; exit 9 ;;
esac
`)
			output := filepath.Join(dir, "github_output")
			env := runnerEnv(contractCommit)
			env["DIGEST"] = sbomIndexDigest
			env["GITHUB_OUTPUT"] = output
			out, err := runStep(t, dir, find, env, bin)
			if (err != nil) != tc.wantErr {
				t.Fatalf("step error = %v, want error %v\n%s", err, tc.wantErr, out)
			}
			if tc.wantErr {
				return
			}
			got, _ := os.ReadFile(output)
			for _, want := range []string{"amd64=" + sbomAMD64Digest, "arm64=" + sbomARM64Digest} {
				if !strings.Contains(string(got), want+"\n") {
					t.Errorf("outputs %q lack %q", got, want)
				}
			}
		})
	}
}

// Each platform image gets its own SBOM, attested on its own digest. The
// index digest never carries one: it is the signed index, nothing else.
func TestTheSignJobAttestsAnSBOMOnEachPlatformDigest(t *testing.T) {
	attest := releaseStepNamed(t, "sign", "Attest an SBOM for each platform image")
	bin, dir := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeStandIn(t, bin, "syft", `echo "syft $*" >> `+calls+`
for a in "$@"; do case "$a" in cyclonedx-json=*) echo '{"bomFormat":"CycloneDX"}' > "${a#cyclonedx-json=}" ;; esac; done
`)
	writeStandIn(t, bin, "cosign", `echo "cosign $*" >> `+calls+"\n")
	env := runnerEnv(contractCommit)
	env["DIGEST"] = sbomIndexDigest
	env["AMD64_DIGEST"] = sbomAMD64Digest
	env["ARM64_DIGEST"] = sbomARM64Digest
	if out, err := runStep(t, dir, attest, env, bin); err != nil {
		t.Fatalf("attest step: %v\n%s", err, out)
	}
	raw, _ := os.ReadFile(calls)
	log := string(raw)
	for _, d := range []string{sbomAMD64Digest, sbomARM64Digest} {
		img := releaseImage + "@" + d
		if !strings.Contains(log, "syft scan registry:"+img+" ") {
			t.Errorf("no SBOM scanned from %s:\n%s", img, log)
		}
		if !regexp.MustCompile(`cosign attest --yes --type cyclonedx --predicate \S+ ` + regexp.QuoteMeta(img) + `\n`).MatchString(log) {
			t.Errorf("no CycloneDX attestation on %s:\n%s", img, log)
		}
	}
	if strings.Contains(log, sbomIndexDigest) {
		t.Errorf("the index digest got an SBOM:\n%s", log)
	}
}

// The run checks each SBOM attestation as a stranger would: by the tag's
// identity, on the platform digest, with that digest as its subject.
func TestTheReleaseRunRefusesAnSBOMForAnotherImage(t *testing.T) {
	verify := releaseStepNamed(t, "sign", "Verify the SBOM attestations")
	statement := func(subject string) string {
		s, _ := json.Marshal(map[string]any{
			"_type":         "https://in-toto.io/Statement/v1",
			"predicateType": "https://cyclonedx.org/bom",
			"subject":       []map[string]any{{"name": releaseImage, "digest": map[string]string{"sha256": strings.TrimPrefix(subject, "sha256:")}}},
			"predicate":     map[string]any{"bomFormat": "CycloneDX"},
		})
		line, _ := json.Marshal(map[string]string{"payloadType": "application/vnd.in-toto+json", "payload": base64.StdEncoding.EncodeToString(s)})
		return string(line)
	}
	for _, tc := range []struct {
		name     string
		subjects map[string]string // platform digest -> subject the stand-in returns
		wantErr  bool
	}{
		{"each on its own digest", map[string]string{sbomAMD64Digest: sbomAMD64Digest, sbomARM64Digest: sbomARM64Digest}, false},
		{"arm64's SBOM names amd64", map[string]string{sbomAMD64Digest: sbomAMD64Digest, sbomARM64Digest: sbomAMD64Digest}, true},
		{"none for arm64", map[string]string{sbomAMD64Digest: sbomAMD64Digest}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			var cases strings.Builder
			for d, subject := range tc.subjects {
				f := filepath.Join(bin, strings.TrimPrefix(d, "sha256:")+".jsonl")
				if err := os.WriteFile(f, []byte(statement(subject)+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				cases.WriteString(`  *"` + releaseImage + "@" + d + `"*) cat ` + f + " ;;\n")
			}
			writeStandIn(t, bin, "cosign", `case "$*" in
  "verify-attestation --type cyclonedx "*"--certificate-identity https://github.com/`+contractRepo+`/.github/workflows/release.yml@`+contractRef+` "*) ;;
  *) echo "unexpected cosign $*" >&2; exit 9 ;;
esac
case "$*" in
`+cases.String()+`  *) echo "no attestation" >&2; exit 1 ;;
esac
`)
			env := runnerEnv(contractCommit)
			env["AMD64_DIGEST"] = sbomAMD64Digest
			env["ARM64_DIGEST"] = sbomARM64Digest
			out, err := runStep(t, t.TempDir(), verify, env, bin)
			if (err != nil) != tc.wantErr {
				t.Fatalf("verify step error = %v, want error %v\n%s", err, tc.wantErr, out)
			}
		})
	}
}

// SBOMs come before latest moves: the latest job waits for the sign job,
// which now ends with the SBOM check.
func TestTheSBOMStepsRunBeforeLatestMoves(t *testing.T) {
	wf := loadReleaseWorkflow(t)
	var names []string
	for _, s := range job(t, wf, "sign").Steps {
		names = append(names, s.Name)
	}
	at := func(n string) int { return slices.Index(names, n) }
	if at("Verify the signature and the provenance") < 0 || at("Find the platform images") < 0 ||
		at("Attest an SBOM for each platform image") < at("Find the platform images") ||
		at("Verify the SBOM attestations") < at("Attest an SBOM for each platform image") {
		t.Fatalf("sign job steps out of order: %v", names)
	}
	if !slices.Contains(job(t, wf, "latest").needs(), "sign") {
		t.Fatal("latest does not wait for the sign job")
	}
}
