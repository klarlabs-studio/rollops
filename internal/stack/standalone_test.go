package stack

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// RollOps installs, starts and does its whole job with none of the other
// factory tools present (owner rule, 2026-12-26: they can use each other,
// but not wired in or required). An integration the operator chooses is
// fine; a sibling tool's code compiled in is not. Libraries RollOps really
// uses (statekit, fortify, bolt, mcp) are not tools.
var siblingModules = []string{"mnemos", "kiln", "warden", "nox", "netrun", "roady", "tokenops", "vorhut"}

func TestRollOpsDependsOnNoSiblingTool(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleRoot(t), "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		path := fields[0]
		if fields[0] == "require" && len(fields) > 1 {
			path = fields[1]
		}
		for _, tool := range siblingModules {
			for _, owner := range []string{"go.klarlabs.de/", "github.com/klarlabs-studio/", "github.com/felixgeelhaar/"} {
				if path == owner+tool || strings.HasPrefix(path, owner+tool+"/") {
					t.Errorf("go.mod requires %s, a sibling tool", path)
				}
			}
		}
	}
}

// internal/stack held blank imports that pinned modules "before any package
// wires them in". A pin nothing uses is a dependency without a reason, and
// one of them (mnemos) was a sibling tool. The package now only documents
// where each library is used.
func TestStackPinsNothing(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(moduleRoot(t), "internal", "stack", "stack.go"), nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range f.Imports {
		t.Errorf("internal/stack imports %s", imp.Path.Value)
	}
}
