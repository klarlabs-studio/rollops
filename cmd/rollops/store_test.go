package main

import (
	"bytes"
	"database/sql"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/cli"
)

func TestLocalV1StartupReportsPendingOriginalWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollops.db")
	t.Setenv("ROLLOPS_DB", path)
	t.Setenv("ROLLOPS_DAEMON", "")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
		CREATE TABLE rollouts (id TEXT, target_ref TEXT, phase TEXT);
		INSERT INTO rollouts VALUES ('ro-pending', 'project/prod/app', 'awaiting-approval')`)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err = run(t.Context(), []string{"target-history", "project/prod/app", "--output", "json"})
	if err == nil || cli.ReportError(&out, io.Discard, err) != 1 ||
		!strings.Contains(out.String(), "rollops migrate state") || strings.Contains(out.String(), "ro-pending") {
		t.Fatalf("startup error = %v, JSON = %s", err, out.String())
	}
}
