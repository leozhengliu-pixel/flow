package main

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
)

// Redis delivers the same project notification after either a successful
// local installation or a missed installation. Its counter alone cannot
// distinguish the two.
func TestLegacyEventInstalledProject(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	for _, mode := range []string{"installed", "behind", "failure", "unsequenced", "unseen", "covered"} {
		t.Run(mode, func(t *testing.T) {
			f := scaleNewFixture(t, 1)
			s, ws := f.service, f.workspace
			ctx := t.Context()
			event := scaleRename(t, f, "remote summary")
			if event.Seq <= 0 {
				t.Fatal("expected a sequenced event")
			}
			event.ClientID = "peer-client"
			if mode != "behind" && mode != "failure" {
				if err := s.store.ReloadWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
			}
			state, err := s.store.WorkspacePeerState(ctx, ws)
			wantCurrent := mode != "behind" && mode != "failure"
			if err != nil || state.Current != wantCurrent || state.Pending || state.EventHead < event.Seq {
				t.Fatalf("fixture state=%+v event=%d err=%v", state, event.Seq, err)
			}
			if _, err := s.coordinator.CacheIncr(ctx, s.workspaceVersionKey(ws)); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "unsequenced":
				event.Seq = 0
			case "unseen":
				event.Seq = state.EventHead + 1
			case "covered":
				s.workspaceVersions.record(ws, 1)
			}
			var calls atomic.Int32
			s.reloadWorkspaceFn = func(ctx context.Context, key string) error {
				calls.Add(1)
				if mode == "failure" {
					return errors.New("missed install")
				}
				return s.store.ReloadWorkspace(ctx, key)
			}
			remote, stop := s.realtime.subscribe(ws)
			defer stop()
			s.remoteEvents.push(ws, event, false, s.applyLegacyRemoteEvents)
			got := drainRealtime(remote)
			if len(got) != 1 {
				t.Fatalf("delivered %d events", len(got))
			}
			// Live SQL snapshot delivery publishes immediately without waiting
			// for workspace reloads, even when the replica is behind or reload fails.
			if !sameLegacyProjectEnvelope(got[0], event) {
				t.Fatalf("lost or altered peer event in mode %s: got=%+v want=%+v", mode, got[0], event)
			}
			// Background reload still runs (with version/installed checks) so
			// routes using the installed copy stay current without a request.
			if err := s.remoteEvents.waitReloadIdle(ctx, ws); err != nil {
				t.Fatal(err)
			}
			wantCalls := int32(1)
			if mode == "installed" || mode == "covered" {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("reload calls=%d want=%d in mode %s", calls.Load(), wantCalls, mode)
			}
			if mode == "failure" {
				if s.workspaceVersions.current(ws) != 0 {
					t.Fatalf("failed reload acknowledged version=%d", s.workspaceVersions.current(ws))
				}
				return
			}
			if s.workspaceVersions.current(ws) != 1 || scaleName(t, f) != "remote summary" {
				t.Fatalf("background reload did not update version/install in mode %s: ver=%d name=%q", mode, s.workspaceVersions.current(ws), scaleName(t, f))
			}
		})
	}
}

func sameLegacyProjectEnvelope(a, b domain.RealtimeEvent) bool {
	return a.ID == b.ID && a.Seq == b.Seq && a.ClientID == b.ClientID && a.Type == b.Type && bytes.Equal(a.Payload, b.Payload)
}

func TestLegacyProjectBatchBoundary(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := scaleNewFixture(t, 1)
	s, ws := f.service, f.workspace
	first := scaleRename(t, f, "earlier")
	second := scaleRename(t, f, "newer")
	if first.Seq <= 0 || first.Seq >= second.Seq {
		t.Fatal("expected increasing cursors")
	}
	ctx := t.Context()
	if err := s.store.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	state, err := s.store.WorkspacePeerState(ctx, ws)
	if err != nil || !state.Current || state.Pending {
		t.Fatal("expected installed state", err)
	}
	if !s.installedLegacyProjectBatch(ctx, ws, []domain.RealtimeEvent{second, first}) {
		t.Fatal("delayed notification forced a reload")
	}
	for _, reason := range []string{"unseen", "mixed", "empty", "missing-id", "cancelled"} {
		batch := []domain.RealtimeEvent{second, first}
		probe, cancel := context.WithCancel(ctx)
		switch reason {
		case "unseen":
			batch[0].Seq = state.EventHead + 1
		case "mixed":
			batch[1].Type = "team.updated"
		case "empty":
			batch = nil
		case "missing-id":
			batch[1].ID = ""
		case "cancelled":
			cancel()
		}
		accepted := s.installedLegacyProjectBatch(probe, ws, batch)
		cancel()
		if accepted {
			t.Fatalf("reused %s batch", reason)
		}
	}
}
