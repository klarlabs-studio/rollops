//go:build integration

// Command admissionprobe runs declaration admission (ADR-0010) the way
// rollopsd wires it, inside the rollopsd image. TestAdmission_ReadOnlyRoot
// starts it there under the production pod's read-only root filesystem, so
// the image's cosign, user and writable paths are the ones being tested and
// the RollOps code is this checkout's.
//
// Usage: admissionprobe <image@digest> <commit> <repository>
package main

import (
	"context"
	"fmt"
	"os"

	"go.klarlabs.de/rollops/internal/boot"
	"go.klarlabs.de/rollops/internal/domain/provenance"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: admissionprobe <image@digest> <commit> <repository>")
		os.Exit(2)
	}
	os.Exit(run(os.Args[1], os.Args[2], os.Args[3]))
}

func run(locator, commit, repository string) int {
	c := boot.Config{Getenv: os.Getenv, Log: os.Stderr}
	env, cleanup, err := c.CosignEnvironment(os.TempDir())
	if err != nil {
		fmt.Fprintln(os.Stderr, "admissionprobe:", err)
		return 1
	}
	defer cleanup()
	c.CosignEnv = env

	admission := c.DeclarationAdmission()
	if admission == nil {
		fmt.Fprintln(os.Stderr, "admissionprobe: admission is not configured")
		return 1
	}
	verdict, err := admission.Admit(context.Background(), locator,
		provenance.SourceRevision{Repository: repository, Revision: commit})
	if err != nil {
		fmt.Fprintln(os.Stderr, "admissionprobe: declaration refused:", err)
		return 1
	}
	fmt.Println("admissionprobe: admitted:", verdict)
	return 0
}
