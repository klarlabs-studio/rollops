package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// The release image is built for linux/amd64 and linux/arm64. A build stage
// without a platform runs once per target platform, so the arm64 compile ran
// under QEMU emulation and took most of the release run. The build stage
// runs on the build platform and cross-compiles for the target instead. The
// binary is the same product either way: Go cross-compiles natively, and the
// CGO setting, the flags and the version stamp below do not change.
var (
	buildStage   = regexp.MustCompile(`(?m)^FROM --platform=\$BUILDPLATFORM golang:\S+ AS build\s*$`)
	targetArgs   = regexp.MustCompile(`(?m)^ARG TARGETOS TARGETARCH\s*$`)
	crossCompile = regexp.MustCompile(`(?m)^RUN CGO_ENABLED=0 GOOS=\$\{TARGETOS\} GOARCH=\$\{TARGETARCH\} go build \\$`)
	buildFlags   = regexp.MustCompile(`(?m)^    -ldflags "-s -w -X go\.klarlabs\.de/rollops/internal/version\.Version=\$\{VERSION\}" \\$`)
	runtimeStage = regexp.MustCompile(`(?m)^FROM alpine:\S+$`)
)

func TestTheImageCrossCompilesWithTheSameBuild(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(raw)
	for _, tt := range []struct {
		name string
		want *regexp.Regexp
	}{
		{name: "the build stage runs on the build platform", want: buildStage},
		{name: "the build stage knows the target platform", want: targetArgs},
		{name: "go build targets that platform with CGO off", want: crossCompile},
		{name: "the build flags and version stamp are unchanged", want: buildFlags},
		{name: "the runtime stage stays per target platform", want: runtimeStage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.want.MatchString(dockerfile) {
				t.Fatalf("Dockerfile has no line matching %s", tt.want)
			}
		})
	}
}
