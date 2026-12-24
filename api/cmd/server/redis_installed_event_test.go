package main

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Redis delivers the same project notification after either a successful
// local installation or a missed installation. Its counter alone cannot
// distinguish the two.
func TestLegacyEventInstalledProject(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	for _, mode := range []string{"installed", "behind", "failure", "unsequenced", "unseen", "covered", "joined", "joined unseen"} {
		t.Run(mode, func(t *testing.T) {
			f := scaleNewFixture(t, 1)
			s, ws := f.service, f.workspace
			ctx := t.Context()
			event := scaleRename(t, f, "remote summary")
			if event.Seq <= 0 {
				t.Fatal("expected a sequenced event")
			}
			event.ClientID = "peer-client"
			joined := mode == "joined" || mode == "joined unseen"
			if mode != "behind" && mode != "failure" && !joined {
				if err := s.store.ReloadWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
			}
			state, err := s.store.WorkspacePeerState(ctx, ws)
			wantCurrent := mode != "behind" && mode != "failure" && !joined
			if err != nil || state.Current != wantCurrent || state.Pending || state.EventHead < event.Seq {
				t.Fatalf("fixture state=%+v event=%d err=%v", state, event.Seq, err)
			}
			if _, err := s.coordinator.CacheIncr(ctx, s.workspaceVersionKey(ws)); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "unsequenced":
				event.Seq = 0
			case "unseen", "joined unseen":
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
			push := func() { s.remoteEvents.push(ws, event, false, s.applyLegacyRemoteEvents) }
			if joined {
				v := &s.workspaceVersions
				load := &workspaceReload{done: make(chan struct{}), reader: make(chan struct{}, 1)}
				v.mu.Lock()
				v.loading = map[string]*workspaceReload{ws: load}
				v.mu.Unlock()
				finished := make(chan struct{})
				go func() { defer close(finished); push() }()
				select {
				case <-load.reader:
					err = s.store.ReloadWorkspace(ctx, ws)
				case <-time.After(5 * time.Second):
					err = errors.New("event listener did not join")
				}
				v.mu.Lock()
				delete(v.loading, ws)
				close(load.done)
				v.mu.Unlock()
				<-finished
				if err != nil {
					t.Fatal(err)
				}
			} else {
				push()
			}
			got := drainRealtime(remote)
			if len(got) != 1 {
				t.Fatalf("delivered %d events", len(got))
			}
			if mode == "failure" {
				if got[0].Type != "workspace.resync_required" || s.workspaceVersions.current(ws) != 0 || calls.Load() != 1 {
					t.Fatal("failed installation published or acknowledged an event")
				}
				return
			}
			if !sameLegacyProjectEnvelope(got[0], event) || s.workspaceVersions.current(ws) != 1 || scaleName(t, f) != "remote summary" {
				t.Fatal("lost event, version or installation")
			}
			want := int32(1)
			if mode == "installed" || mode == "covered" || mode == "joined" {
				want = 0
			}
			if calls.Load() != want {
				t.Fatalf("reload calls=%d want=%d", calls.Load(), want)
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
