package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/cli"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

func TestLocalEmergencyFreezeHonorsPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.db")
	policy := filepath.Join(dir, "policy.yaml")
	t.Setenv("ROLLOPS_DB", path)
	t.Setenv("ROLLOPS_DAEMON", "")
	t.Setenv("ROLLOPS_POLICY_FILE", policy)

	for _, tc := range []struct {
		name, role, reason string
		args               []string
		active, denied     bool
		retired            bool
	}{
		{name: "viewer cannot engage", role: "viewer", args: []string{"freeze", "incident"}, denied: true},
		{name: "admin engages", role: "admin", args: []string{"freeze", "incident"}, active: true, reason: "incident"},
		{name: "viewer cannot lift", role: "viewer", args: []string{"unfreeze"}, active: true, denied: true, reason: "incident"},
		{name: "retired alias cannot lift", role: "admin", args: []string{"rollout", "unfreeze"}, active: true, retired: true, reason: "incident"},
		{name: "admin lifts", role: "admin", args: []string{"unfreeze"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf("roles:\n  - name: viewer\n    grants:\n      - perm: rollouts.status\nbindings:\n  - subject: %q\n    roles: [%s]\n", "human:"+localUser().Name, tc.role)
			if err := os.WriteFile(policy, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			err := run(t.Context(), tc.args)
			if tc.retired {
				if err == nil || !strings.Contains(err.Error(), `unknown command "unfreeze"`) {
					t.Fatalf("run(%v): %v, want unknown command", tc.args, err)
				}
			} else if tc.denied && (err == nil || cli.ReportError(io.Discard, io.Discard, err) != 3) || !tc.denied && err != nil {
				t.Fatalf("run(%v): %v, want denied = %v", tc.args, err, tc.denied)
			}
			db, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			state, err := db.LoadFreeze(t.Context())
			if err != nil || state.Active != tc.active || state.Reason != tc.reason {
				t.Fatalf("persisted freeze = %+v, %v, want active = %v, reason = %q", state, err, tc.active, tc.reason)
			}
		})
	}
}
