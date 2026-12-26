package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestRecordJournalCaptureCommand(t *testing.T) {
	var stdout bytes.Buffer
	// The command points the global loggers at stderr, so background
	// goroutines that earlier tests left logging write here concurrently.
	stderr := &lockedBuffer{}
	if code := recordJournalCaptureCommand([]string{"rebuild"}, &stdout, stderr); code != 2 {
		t.Fatalf("unknown action exited %d", code)
	}
	t.Setenv("FLOW_DATABASE_DRIVER", "sqlite")
	path := filepath.Join(t.TempDir(), "capture.db")
	t.Setenv("FLOW_DATABASE_PATH", path)
	if code := recordJournalCaptureCommand([]string{"status"}, &stdout, stderr); code != 2 {
		t.Fatalf("status of an absent database exited %d", code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("status created the database: %v", err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	code := recordJournalCaptureCommand([]string{"status"}, &stdout, stderr)
	if code != 2 || !strings.Contains(stderr.String(), "retry status after migration") || !strings.Contains(stderr.String(), "#mysql-without-trigger-authority") {
		t.Fatalf("status before journal installation exited %d: %s", code, stderr.String())
	}
	repo, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	for index, action := range []string{"status", "resync", "status"} {
		stdout.Reset()
		if code := recordJournalCaptureCommand([]string{action}, &stdout, stderr); code != 0 {
			t.Fatalf("%s exited %d: %s", action, code, stderr.String())
		}
		var report struct {
			Action string                           `json:"action"`
			Status store.RecordJournalCaptureStatus `json:"status"`
			Count  int                              `json:"workspaces"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || report.Action != action || !report.Status.TriggersRecorded || !report.Status.Enabled {
			t.Fatalf("%s report %s: %v", action, stdout.String(), err)
		}
		wantGaps := min(index, 1)
		if report.Status.UncoveredWorkspaces != wantGaps || action == "resync" && report.Count != 1 || action == "status" && report.Status.Capture != "" {
			t.Fatalf("%s report %+v, want %d uncovered workspaces", action, report, wantGaps)
		}
	}
	// Dropping triggers is a MySQL application-capture step.
	if code := recordJournalCaptureCommand([]string{"drop-triggers"}, &stdout, stderr); code != 2 {
		t.Fatalf("drop-triggers on SQLite exited %d", code)
	}
}
