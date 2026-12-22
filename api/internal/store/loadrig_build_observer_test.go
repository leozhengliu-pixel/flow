//go:build loadtest

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestLoadRigBuildOwnership(t *testing.T) {
	stop := EnableLoadRigBuilds()
	defer stop()
	_, view, ws := coldIncrementalFixture(t)
	q := &reloadQueueTest{t: t, view: view, ws: ws}
	b := &view.metadataResidency.reloadBuilds
	trace := &WorkspaceReloadTrace{}
	ctx, release, err := b.acquireReload(WithWorkspaceReloadTrace(t.Context(), trace), ws, "comment")
	if err != nil {
		t.Fatal(err)
	}
	markBuildPhase(ctx, "full.projects")
	if _, unexpected, ok := b.tryReload(ctx, ws, "checkpoint"); ok {
		unexpected()
		t.Fatal("acquired occupied slot")
	}
	req, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		done <- view.tryRefreshKnownMetadataSource(context.WithValue(req, documentSaveCatchUpKey{}, ws), ws)
	}()
	for q.members() != 2 {
		select {
		case <-done:
			t.Fatal("document did not wait")
		case <-time.After(time.Millisecond):
		}
	}
	during := LoadRigBuildSnapshot()
	cancel()
	if <-done {
		t.Fatal("canceled refresh succeeded")
	}
	markBuildPhase(ctx, "full.normalize")
	release()
	after := LoadRigBuildSnapshot()
	if trace.BuildID == 0 || after.Lost != 0 || after.Overflow != 0 || after.From > during.Until {
		t.Fatal("bad trace bounds")
	}
	var holder, wait LoadRigBuildSpan
	for _, s := range during.Spans {
		if s.Kind == "active" && s.ID == trace.BuildID {
			holder = s
		}
		if s.Kind == "waiting" && s.Role == "document" {
			wait = s
		}
	}
	if holder.Phase != "full.projects" || holder.Slot != wait.Slot || wait.ID == holder.ID ||
		wait.Start < holder.Start || wait.End != during.Until || holder.End != during.Until {
		t.Fatalf("wrong owner %+v or waiter %+v", holder, wait)
	}
	var canceled, busy, finished bool
	for _, s := range after.Spans {
		if s.Slot != holder.Slot {
			continue
		}
		switch s.Kind {
		case "canceled":
			canceled = s.ID == wait.ID && s.Start == wait.Start && s.End >= wait.End
		case "busy":
			busy = s.Start == s.End && s.Role == "checkpoint"
		case "hold":
			if s.Phase == "full.normalize" {
				finished = s.ID == holder.ID && s.Start >= holder.End
			}
		case "active", "waiting":
			t.Fatal("leaked reservation")
		}
	}
	data, err := json.Marshal(after)
	if !canceled || !busy || !finished || err != nil || bytes.Contains(data, []byte(ws)) {
		t.Fatalf("canceled=%v busy=%v finished=%v err=%v", canceled, busy, finished, err)
	}
	stop()
	if LoadRigBuildSnapshot().PID != 0 {
		t.Fatal("listener shutdown retained the trace")
	}
}

func TestLoadRigBuildLimits(t *testing.T) {
	r := newBuildRecorder()
	a := buildSlotKey{&residentImageBuilds{}, "a"}
	b := buildSlotKey{a.builds, "b"}
	ticket := r.enter(a, "peer")
	ticket.phase("delta.scan")
	for i := range buildRingSize {
		ticket.phase([]string{"delta.install", "delta.scan"}[i%2])
	}
	for range buildLiveLimit - 1 {
		r.enter(b, "document")
	}
	if r.enter(a, "writer").recorder != nil {
		t.Fatal("exceeded live cap")
	}
	snapshot := r.snapshot()
	if snapshot.Lost != 1 || snapshot.Overflow != 1 || len(snapshot.Spans) != buildRingSize+buildLiveLimit {
		t.Fatal("expected bounded partial evidence")
	}
	for _, s := range snapshot.Spans {
		if s.Role == "document" && s.Slot == ticket.id {
			t.Fatal("mixed workspaces")
		}
	}
}

func TestLoadRigBuildHandoff(t *testing.T) {
	defer EnableLoadRigBuilds()()
	b := &residentImageBuilds{}
	ctx := t.Context()
	_, unlock, ok := b.tryReload(ctx, "a", "checkpoint")
	if !ok {
		t.Fatal("missing slot")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := b.acquireReload(canceled, "a", "peer"); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation")
	}
	done := make(chan error, 1)
	go func() {
		current, release, err := b.acquireReload(ctx, "a", "peer")
		if err == nil {
			markBuildPhase(current, "delta.scan")
			release()
		}
		done <- err
	}()
	for {
		b.mu.Lock()
		queued := b.locks["a"].waiters == 2
		b.mu.Unlock()
		if queued {
			break
		}
		time.Sleep(time.Millisecond)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var last int64
	var slot uint64
	for _, s := range LoadRigBuildSnapshot().Spans {
		if s.Kind != "hold" {
			continue
		}
		if s.Start < last || slot != 0 && slot != s.Slot {
			t.Fatal("handoff overlap or split identity")
		}
		last, slot = s.End, s.Slot
	}
	if last == 0 || len(rigBuilds.Load().slots) != 0 {
		t.Fatal("lost holds or leaked slot")
	}
}
