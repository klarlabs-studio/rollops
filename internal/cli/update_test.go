package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/internal/version"
)

func TestCLIUpdateCheckJSONWithoutTerminal(t *testing.T) {
	for _, command := range []string{"version", "doctor"} {
		t.Run(command, func(t *testing.T) {
			app, out, _ := newApp(t)
			app.CheckUpdate = func(context.Context) version.Update {
				t.Fatal("update check ran without a terminal")
				return version.Update{}
			}
			t.Setenv("ROLLOPS_CLUSTERS", "")
			app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
			if err := app.Run(t.Context(), []string{command, "--output", "json"}); err != nil {
				t.Fatal(err)
			}
			var result struct {
				Version     string `json:"version"`
				OK          bool   `json:"ok"`
				UpdateCheck struct {
					Status string `json:"status"`
				} `json:"update_check"`
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatalf("expected JSON, got %q: %v", out.String(), err)
			}
			if result.UpdateCheck.Status != "not_checked" {
				t.Errorf("update check = %+v", result.UpdateCheck)
			}
			if command == "version" && result.Version != version.Version {
				t.Errorf("version = %q, want %q", result.Version, version.Version)
			}
			if command == "doctor" && !result.OK {
				t.Error("doctor did not report success")
			}
		})
	}
}

func TestCLIUpdateNoticeOutput(t *testing.T) {
	t.Setenv("ROLLOPS_CLUSTERS", "")
	for _, command := range []string{"version", "doctor"} {
		t.Run(command, func(t *testing.T) {
			app, out, _ := newApp(t)
			app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
			if err := app.Run(t.Context(), []string{command}); err != nil {
				t.Fatal(err)
			}
			plain := out.String()

			var stderr bytes.Buffer
			app.ErrOut = &stderr
			app.Interactive = true
			update := version.Update{
				Status: version.UpdateAvailable, LatestVersion: "1.5.0", CurrentVersion: "1.4.2",
			}
			app.CheckUpdate = func(context.Context) version.Update { return update }
			out.Reset()
			if err := app.Run(t.Context(), []string{command}); err != nil {
				t.Fatal(err)
			}
			if out.String() != plain || stderr.String() != "1.5.0 is out, you have 1.4.2\n" {
				t.Errorf("stdout = %q, stderr = %q", out.String(), stderr.String())
			}

			out.Reset()
			stderr.Reset()
			if err := app.Run(t.Context(), []string{command, "--output=json"}); err != nil {
				t.Fatal(err)
			}
			var result struct {
				UpdateCheck version.Update `json:"update_check"`
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.UpdateCheck != update || stderr.Len() != 0 {
				t.Errorf("stdout = %q, stderr = %q, JSON error = %v", out.String(), stderr.String(), err)
			}

			for _, status := range []string{version.NotChecked, version.UpToDate} {
				update = version.Update{Status: status}
				out.Reset()
				if err := app.Run(t.Context(), []string{command}); err != nil {
					t.Fatal(err)
				}
				if out.String() != plain || stderr.Len() != 0 {
					t.Errorf("%s: stdout = %q, stderr = %q", status, out.String(), stderr.String())
				}
			}
		})
	}
}

func TestCLIUpdateCheckStaysOutOfOtherCommands(t *testing.T) {
	app, _, _ := newApp(t)
	app.ErrOut = &bytes.Buffer{}
	app.Interactive = true
	app.CheckUpdate = func(context.Context) version.Update {
		t.Fatal("update check ran from another command")
		return version.Update{}
	}
	for _, command := range []string{"help", "plan", "deploy", "rollout", "reconcile"} {
		_ = app.Run(t.Context(), []string{command})
	}
}
