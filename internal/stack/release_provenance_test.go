package stack

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/security"
)

// The contract between the release run and admission (#381): the provenance
// the run writes must pass the verifier rollopsd applies to every app, and
// the run's own check must refuse provenance for another commit or digest.
// Both run the workflow's scripts as written, so the two cannot drift.

const (
	contractRepo    = "klarlabs-studio/rollops"
	contractRef     = "refs/tags/v1.5.0"
	contractCommit  = "0123456789abcdef0123456789abcdef01234567"
	contractDigest  = "sha256:4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c4a5c"
	contractBuilder = "https://github.com/" + contractRepo + "/.github/workflows/release.yml@" + contractRef
)

func signStep(t *testing.T, name string) releaseStep {
	t.Helper()
	for _, s := range job(t, loadReleaseWorkflow(t), "sign").Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("the sign job has no step %q", name)
	return releaseStep{}
}

func runStep(t *testing.T, dir string, s releaseStep, env map[string]string, path string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed; the release runner has it")
	}
	cmd := exec.Command("bash", "-c", s.Run)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + path + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func runnerEnv(commit string) map[string]string {
	return map[string]string{
		"GITHUB_SERVER_URL":   "https://github.com",
		"GITHUB_REPOSITORY":   contractRepo,
		"GITHUB_REF":          contractRef,
		"GITHUB_REF_NAME":     "v1.5.0",
		"GITHUB_SHA":          commit,
		"GITHUB_WORKFLOW_REF": contractRepo + "/.github/workflows/release.yml@" + contractRef,
		"GITHUB_RUN_ID":       "4242",
		"GITHUB_RUN_ATTEMPT":  "1",
		"GITHUB_EVENT_NAME":   "push",
		"DIGEST":              contractDigest,
	}
}

// writeProvenance runs the workflow's predicate step and returns the cosign
// verify-attestation output line for it, as cosign would print it.
func writeProvenance(t *testing.T, commit string) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := runStep(t, dir, signStep(t, "Write the provenance predicate"), runnerEnv(commit), ""); err != nil {
		t.Fatalf("predicate step: %v\n%s", err, out)
	}
	predicate, err := os.ReadFile(filepath.Join(dir, "predicate.json"))
	if err != nil {
		t.Fatal(err)
	}
	statement, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"predicateType": security.SLSAPredicateType,
		"subject": []map[string]any{{
			"name":   releaseImage,
			"digest": map[string]string{"sha256": strings.TrimPrefix(contractDigest, "sha256:")},
		}},
		"predicate": json.RawMessage(predicate),
	})
	if err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(map[string]string{
		"payloadType": "application/vnd.in-toto+json",
		"payload":     base64.StdEncoding.EncodeToString(statement),
	})
	return string(line)
}

func TestTheReleaseProvenancePassesAdmission(t *testing.T) {
	attestation := writeProvenance(t, contractCommit)
	verifier := func(builders ...string) security.ProvenanceVerifier {
		return security.ProvenanceVerifier{
			CertIdentity: contractBuilder, CertOIDCIssuer: releaseIssuer, AllowedBuilders: builders,
			Run: func(_ context.Context, name string, args ...string) (string, error) {
				joined := strings.Join(args, " ")
				if name != "cosign" || !strings.Contains(joined, "--certificate-identity "+contractBuilder) ||
					!strings.Contains(joined, "--certificate-oidc-issuer "+releaseIssuer) {
					t.Errorf("admission ran %s %s", name, joined)
				}
				return attestation, nil
			},
		}
	}
	ok, detail, err := verifier("https://github.com/"+contractRepo+"/.github/workflows/release.yml@").
		Verify(t.Context(), releaseImage+"@"+contractDigest)
	if err != nil || !ok || !strings.Contains(detail, contractCommit[:7]) {
		t.Fatalf("admission refused the release provenance: ok=%v detail=%q err=%v", ok, detail, err)
	}
	if ok, detail, _ := verifier("https://github.com/klarlabs-studio/kiln@").Verify(t.Context(), releaseImage+"@"+contractDigest); ok {
		t.Fatalf("a different builder policy accepted it: %s", detail)
	}
	noCommit := writeProvenance(t, "")
	v := verifier("https://github.com/" + contractRepo + "/.github/workflows/release.yml@")
	v.Run = func(context.Context, string, ...string) (string, error) { return noCommit, nil }
	if ok, detail, _ := v.Verify(t.Context(), releaseImage+"@"+contractDigest); ok {
		t.Fatalf("provenance without a commit passed: %s", detail)
	}
}

// The run's own verify step, with a stand-in cosign that reports the given
// attestation: it passes for this tag's commit and digest only.
func TestTheReleaseRunRefusesProvenanceForAnotherCommitOrDigest(t *testing.T) {
	verify := signStep(t, "Verify the signature and the provenance")
	for _, tc := range []struct {
		name    string
		commit  string
		digest  string
		wantErr bool
	}{
		{"this commit and digest", contractCommit, contractDigest, false},
		{"another commit", strings.Repeat("f", 40), contractDigest, true},
		{"another digest", contractCommit, "sha256:" + strings.Repeat("b", 64), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			attestations := filepath.Join(bin, "attestations.jsonl")
			if err := os.WriteFile(attestations, []byte(writeProvenance(t, contractCommit)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			fake := "#!/bin/sh\ncase \"$1\" in\n  verify-attestation) cat " + attestations + " ;;\n  verify) echo '[]' ;;\n  *) exit 9 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(bin, "cosign"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			env := runnerEnv(tc.commit)
			env["DIGEST"] = tc.digest
			out, err := runStep(t, t.TempDir(), verify, env, bin)
			if (err != nil) != tc.wantErr {
				t.Fatalf("verify step error = %v, want error %v\n%s", err, tc.wantErr, out)
			}
		})
	}
}
