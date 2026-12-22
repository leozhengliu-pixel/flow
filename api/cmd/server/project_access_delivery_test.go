package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func inLiveEpochRead() bool {
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".readLiveEventEpoch") {
			return true
		}
		if !more {
			return false
		}
	}
}

func TestProjectFrameAccessRace(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	srv := &server{store: repo, realtime: newRealtimeHub()}
	initial, err := srv.readEventAuthority(t.Context(), ws)
	if err != nil || initial.epoch == "" {
		t.Fatal("missing authority", err)
	}
	r := scaleRequest(ws, f.data.Viewer)
	var writes, principals, sql int
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
		sql++
		if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
			principals++
		}
		if !strings.Contains(q, "workspace_authz_epochs") || !inLiveEpochRead() || writes >= 8 {
			return
		}
		writes++
		name := fmt.Sprintf("Concurrent edit %d", writes)
		item := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-hidden-project", map[string]string{"name": name}, ws, http.StatusOK)
		if item.Name != name {
			t.Fatal("failed to edit unrelated project")
		}
	}))
	event := domain.RealtimeEvent{ID: "project-access-race", Type: "project.updated", AggregateID: "scope-allowed-project", Payload: json.RawMessage("{}")}
	frame, handled, err := srv.sharedEventFrame(r, event)
	defer frame.Close()
	now, readErr := srv.readEventAuthority(t.Context(), ws)
	if readErr != nil || initial.epoch != now.epoch || writes == 0 || now.version.Metadata-initial.version.Metadata != int64(writes) {
		t.Fatalf("unexpected authority after %d writes: %v", writes, readErr)
	}
	t.Logf("writes=%d principals=%d SQL=%d", writes, principals, sql)
	if err != nil || !handled || !frame.Visible() || writes != 1 || principals != 1 {
		t.Fatalf("unrelated edits forced access retry: %v", err)
	}
	got, err := frame.Event()
	if err != nil || got.ID != event.ID || !strings.Contains(string(got.Payload), "Allowed project") {
		t.Fatal("wrong projection", err)
	}
	event.ID = "project-access-hot"
	next, handled, err := srv.sharedEventFrame(r, event)
	defer next.Close()
	if err != nil || !handled || !next.Visible() || principals != 1 || writes != 1 {
		t.Fatal("expected hot access reuse", err)
	}

	policy, err := srv.sharedEventPolicy(t.Context(), ws, now.version)
	if err != nil {
		t.Fatal(err)
	}
	var strictReads int
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
			strictReads++
		}
	})
	for i := 0; i < 2; i++ {
		strict, err := srv.cachedEventAccess(ctx, policy, now, f.data.Viewer.ID, nil)
		if err != nil || strictReads != 1 || strict.SourceVersion() != now.version {
			t.Fatalf("strict access after live delivery: reads=%d err=%v", strictReads, err)
		}
	}
}
