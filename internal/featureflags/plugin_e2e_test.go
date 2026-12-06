package featureflags

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
)

var buildFlagPlugin = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "rollops-flagplugin-")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "flagplugin")
	cmd := exec.Command("go", "build", "-o", bin, "./testdata/flagplugin")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", &exec.ExitError{ProcessState: cmd.ProcessState, Stderr: out}
	}
	return bin, nil
})

func TestBuildReviewedProvider_RejectsBadPin(t *testing.T) {
	bin, err := buildFlagPlugin()
	if err != nil {
		t.Fatal(err)
	}
	// No generous bound needed: this fails on the sha256 mismatch before any subprocess
	// is launched.
	if _, err := BuildReviewedProvider(t.Context(), &config.FeatureFlags{Plugin: bin, SHA256: strings.Repeat("0", 64), Flag: "x"}); err == nil {
		t.Fatal("wrong pin must be rejected")
	}
}
