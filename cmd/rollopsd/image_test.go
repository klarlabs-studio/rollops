package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The runtime stage of the rollopsd image enforces minimum apk versions
// ("busybox>=…") so a rebuild of the same base digest cannot fall behind a
// security fix. A floor is a version of one Alpine branch: after a base bump
// it may name an older branch's package, which every version of the new
// branch satisfies, so it enforces nothing while it still reads as a guard.
// v1.2.3's busybox floor was 3.24's after the move to 3.25.
//
// The Dockerfile therefore states the branch its floors were checked against,
// and this test fails when that is not the branch the runtime stage builds
// on. A base bump has to re-check the floors against the new branch's index
// and update the marker with them.

var (
	runtimeBase   = regexp.MustCompile(`(?m)^FROM alpine:(\d+\.\d+)@sha256:[0-9a-f]{64}\s*$`)
	baseTagNote   = regexp.MustCompile(`(?m)^# alpine:(\d+\.\d+)\s*$`)
	floorsChecked = regexp.MustCompile(`(?m)^# apk floors checked against alpine (\d+\.\d+)\s*$`)
)

var errFloorsStale = errors.New("apk floors were not checked against the runtime base")

// alpineFloorDrift reports whether the runtime stage's apk floors and its tag
// note name the Alpine branch the stage builds on.
func alpineFloorDrift(dockerfile string) error {
	base := runtimeBase.FindAllStringSubmatch(dockerfile, -1)
	if len(base) != 1 {
		return fmt.Errorf("want one runtime stage FROM alpine:<branch>@sha256:<digest>, found %d", len(base))
	}
	branch := base[0][1]

	note := baseTagNote.FindAllStringSubmatch(dockerfile, -1)
	if len(note) != 1 || note[0][1] != branch {
		return fmt.Errorf("the comment naming the runtime base must read %q", "# alpine:"+branch)
	}

	checked := floorsChecked.FindAllStringSubmatch(dockerfile, -1)
	if len(checked) != 1 {
		return fmt.Errorf("%w: want one %q line", errFloorsStale, "# apk floors checked against alpine "+branch)
	}
	if checked[0][1] != branch {
		return fmt.Errorf("%w: checked against %s, the base is %s", errFloorsStale, checked[0][1], branch)
	}
	return nil
}

func TestAlpineFloorDrift(t *testing.T) {
	const digest = "@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc"
	dockerfile := func(note, from, checked string) string {
		return strings.Join([]string{
			"FROM golang:1.27.5-alpine" + digest + " AS build",
			note,
			"FROM " + from + digest,
			checked,
			"RUN apk add --no-cache 'busybox>=1.38.0-r13'",
		}, "\n") + "\n"
	}
	cases := []struct {
		name      string
		in        string
		wantErr   bool
		wantStale bool
	}{
		{"floors match the base", dockerfile("# alpine:3.25", "alpine:3.25", "# apk floors checked against alpine 3.25"), false, false},
		{"base bumped, floors not re-checked", dockerfile("# alpine:3.26", "alpine:3.26", "# apk floors checked against alpine 3.25"), true, true},
		{"no floor marker", dockerfile("# alpine:3.25", "alpine:3.25", ""), true, true},
		{"tag note left behind", dockerfile("# alpine:3.24", "alpine:3.25", "# apk floors checked against alpine 3.25"), true, false},
		{"runtime base without digest", dockerfile("# alpine:3.25", "alpine:3.25 #", "# apk floors checked against alpine 3.25"), true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := alpineFloorDrift(c.in)
			if (err != nil) != c.wantErr {
				t.Fatalf("alpineFloorDrift() = %v, want error %v", err, c.wantErr)
			}
			if errors.Is(err, errFloorsStale) != c.wantStale {
				t.Fatalf("alpineFloorDrift() = %v, want errFloorsStale %v", err, c.wantStale)
			}
		})
	}
}

func TestDockerfileFloorsMatchRuntimeBase(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if err := alpineFloorDrift(string(raw)); err != nil {
		t.Fatalf("Dockerfile: %v; check each apk floor against the new branch's APKINDEX", err)
	}
}
