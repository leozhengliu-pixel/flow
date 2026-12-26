package main

import (
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

// A notification alone does not prove that this process installed a write.
// A later, unrelated event must not bridge the missing version either.
func TestProjectInstallReceiptGap(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f, ws := routeTemperatureGuardFixture(t)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "project-install", ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	s := &server{store: f.probe, coordinator: coordinator}
	s.coordinationStarted.Store(true)
	_ = newTestHandler(t, s)
	check := func(wantShared, wantLocal int64) {
		t.Helper()
		got, err := s.sharedWorkspaceVersion(t.Context(), ws)
		if err != nil || got != wantShared || s.workspaceVersions.current(ws) != wantLocal {
			t.Fatalf("shared=%d applied=%d want=%d/%d err=%v", got, s.workspaceVersions.current(ws), wantShared, wantLocal, err)
		}
	}
	s.publishRealtime(ws, domain.RealtimeEvent{Type: "document.created", ID: "doc1", Seq: 1})
	check(1, 1)
	s.publishRealtime(ws, domain.RealtimeEvent{Type: "project.updated", ID: "no-local-install", Seq: 2, AggregateID: "other"})
	check(2, 1)
	s.publishRealtime(ws, domain.RealtimeEvent{Type: "document.created", ID: "doc3", Seq: 3})
	check(3, 1)
	if err := s.ensureCurrentWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	check(3, 3)
}
