//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"flow/api/internal/store"
)

var (
	loadRigProjectMarker = flag.String("loadrig.project-marker", "", "fresh offline flow_run marker")
	loadRigProjectPhase  = flag.Int("loadrig.project-phase", 0, "project phase for the offline clone (4 or 5)")
	loadRigProjectPort   = flag.Int("loadrig.project-port", 0, "first of the two stopped replica ports")
)

// Invoked only by start --project-split-4/5, after optional probes have exited.
// Keep both loopback listeners reserved even if the SQL operation is cancelled.
func TestLoadRigPrepareProjectSplit(t *testing.T) {
	if *loadRigProjectMarker == "" && *loadRigProjectPhase == 0 {
		t.Skip("requires a freshly cloned offline load rig")
	}
	if *loadRigProjectMarker == "" || (*loadRigProjectPhase != 4 && *loadRigProjectPhase != 5) {
		t.Fatal("need a fresh database marker and an explicit project phase 4 or 5")
	}
	config := loadRigDatabaseConfig(t)
	raw, err := os.ReadFile(os.Getenv("FLOW_LOADRIG_FIXTURE"))
	var fixture loadRigFixture
	if err != nil || json.Unmarshal(raw, &fixture) != nil || fixture.Workspace != loadRigWorkspace ||
		fixture.WorkspaceID == "" || len(fixture.Issues) == 0 || len(fixture.Projects) == 0 {
		t.Fatal("missing load rig workspace or projects")
	}
	run := store.LoadRigProjectRun{
		Marker: *loadRigProjectMarker, WorkspaceID: fixture.WorkspaceID, ProjectID: fixture.Projects[0].ID,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 19*time.Minute)
	defer cancel()
	if err := withOfflineRigPorts(*loadRigProjectPort, func() error {
		return run.PrepareProjectSplit(ctx, config, *loadRigProjectPhase)
	}); err != nil {
		t.Fatalf("prepare project split: %v", err)
	}
	t.Logf("project split phase=%d catalog=ready", *loadRigProjectPhase)
}

func withOfflineRigPorts(first int, prepare func() error) error {
	if first < 1 || first >= 65535 {
		return fmt.Errorf("invalid project rig port %d", first)
	}
	for _, port := range []int{first, first + 1} {
		listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return fmt.Errorf("reserve stopped replica: %w", err)
		}
		defer listener.Close()
	}
	return prepare()
}

func TestLoadRigProjectSplitOffline(t *testing.T) {
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	for _, first := range []int{0, 65535, port, port - 1} {
		if err := withOfflineRigPorts(first, func() error {
			t.Fatal("prepared without both ports")
			return nil
		}); err == nil {
			t.Fatalf("accepted invalid or busy pair at %d", first)
		}
	}
}
