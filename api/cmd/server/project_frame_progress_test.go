package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestProjectFrameUnrelatedWriteProgress(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	s := &server{store: repo, realtime: newRealtimeHub()}
	const p = "scope-allowed-project"
	const q = "scope-hidden-project"
	before, err := s.readEventAuthority(t.Context(), ws)
	if err != nil || before.epoch == "" {
		t.Fatalf("initial epoch %v", err)
	}
	key := store.RecordKey{Kind: "projects", ID: p}
	version, deleted, err := repo.RecordVersion(t.Context(), ws, key)
	if err != nil || deleted || version == "" {
		t.Fatalf("missing target version %v", err)
	}
	for _, n := range []int{0, 1, 8} {
		t.Run(fmt.Sprintf("writes-%d", n), func(t *testing.T) {
			r := scaleRequest(ws, f.data.Viewer)
			start, err := s.readEventAuthority(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			calls, writes, sql := 0, 0, 0
			r = r.WithContext(store.WithSQLStatementArgsObserverForTesting(r.Context(), func(stmt string, args []any) {
				sql++
				if !strings.Contains(stmt, "SELECT version,deleted FROM record_versions") || len(args) != 3 || args[2] != p {
					return
				}
				calls++
				if writes >= n {
					return
				}
				writes++
				name := fmt.Sprintf("Other project %d-%d", n, writes)
				got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+q, map[string]string{"name": name}, ws, http.StatusOK)
				if got.ID != q || got.Name != name {
					t.Error("unrelated write failed")
				}
			}))
			event := domain.RealtimeEvent{ID: fmt.Sprintf("project-test-%d", n), Type: "project.updated", AggregateID: p, Payload: json.RawMessage("{}")}
			frame, handled, frameErr := s.sharedEventFrame(r, event)
			defer frame.Close()
			end, err := s.readEventAuthority(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			v, d, err := repo.RecordVersion(t.Context(), ws, key)
			if err != nil || d || v != version || start.epoch != end.epoch || start.version.WorkspaceID != end.version.WorkspaceID || writes > n || (n > 0 && writes < 1) || end.version.Metadata-start.version.Metadata != int64(writes) {
				t.Fatalf("proof changed writes=%d calls=%d epochSame=%t revisionDelta=%d issuesSame=%t recordSame=%t err=%v", writes, calls, start.epoch == end.epoch, end.version.Metadata-start.version.Metadata, start.version.Issues == end.version.Issues, v == version, err)
			}
			t.Logf("writes=%d builds=%d SQL=%d issuesDelta=%d handled=%t visible=%t stale=%t err=%v", writes, calls, sql, end.version.Issues-start.version.Issues, handled, frame.Visible(), errors.Is(frameErr, errRealtimeProjectionStale), frameErr)
			if calls != 1 || writes != min(1, n) || sql > 24 {
				t.Errorf("unrelated changes caused excess work: builds=%d writes=%d SQL=%d", calls, writes, sql)
			}
			if frameErr != nil || !handled || !frame.Visible() {
				t.Fatalf("no frame for unchanged project")
			}
			got, err := frame.Event()
			if err != nil || got.ID != event.ID || got.AggregateID != p || !strings.Contains(string(got.Payload), "Allowed project") {
				t.Fatal("unexpected project frame")
			}
			if n > 0 {
				cancelled, cancel := context.WithCancel(t.Context())
				cancel()
				if err := frame.Validate(cancelled); !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled frame: %v", err)
				}
			}
			if n == 8 {
				if err := frame.Validate(t.Context()); err != nil {
					t.Fatal(err)
				}
				authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+p, map[string]string{"name": "New name"}, ws, http.StatusOK)
				if err := frame.Validate(t.Context()); !errors.Is(err, errRealtimeProjectionStale) {
					t.Fatalf("target changed after projection: %v", err)
				}
			}
		})
	}
}

func TestProjectFrameCurrentBinding(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	s := &server{store: repo, realtime: newRealtimeHub()}
	a, err := s.readEventAuthority(t.Context(), ws)
	if err != nil || a.epoch == "" {
		t.Fatal("missing epoch")
	}
	const p = "scope-allowed-project"
	v, deleted, err := repo.RecordVersion(t.Context(), ws, store.RecordKey{Kind: "projects", ID: p})
	if err != nil || deleted || v == "" {
		t.Fatal("missing version")
	}
	for _, c := range []struct {
		w, e, k, r string
		want       bool
	}{
		{a.version.WorkspaceID, a.epoch, p, v, true},
		{a.version.WorkspaceID + "x", a.epoch, p, v, false},
		{a.version.WorkspaceID, a.epoch + "0", p, v, false},
		{a.version.WorkspaceID, a.epoch, p + "x", v, false},
		{a.version.WorkspaceID, a.epoch, p, v + "0", false},
		{a.version.WorkspaceID, a.epoch, strings.ToUpper(p), v, false},
	} {
		calls := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { calls++ })
		ok, err := repo.LinkedProjectEventCurrent(ctx, ws, c.w, c.e, c.k, c.r, nil)
		if err != nil || ok != c.want || calls != 1 {
			t.Fatalf("current=%t want=%t sql=%d err=%v", ok, c.want, calls, err)
		}
	}
}

// Keep the target at the same revision while another replica narrows the
// authenticated viewer's team selection. The retained frame must not escape.
func TestProjectFramePeerScopeChange(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	_, key := apiKeyScopeCredential(t, f, "user", "selected", []string{"scope-public"}, []string{"read"})
	reader := openScaleServerTestStore(t, config)
	s := &server{store: reader, realtime: newRealtimeHub()}
	const id = "scope-allowed-project"
	target := store.RecordKey{Kind: "projects", ID: id}
	v, deleted, err := reader.RecordVersion(t.Context(), ws, target)
	if err != nil || deleted || v == "" {
		t.Fatal("missing project", err)
	}
	r := (scalePrincipal{user: f.data.Viewer, key: &key}).request(ws)
	writes, proofs := 0, 0
	r = r.WithContext(store.WithSQLStatementArgsObserverForTesting(r.Context(), func(stmt string, args []any) {
		if strings.Contains(stmt, "JOIN workspace_metadata_records p ON") && strings.Contains(stmt, "JOIN record_versions v ON") {
			proofs++
		}
		if strings.Contains(stmt, "SELECT version,deleted FROM record_versions") && len(args) == 3 && args[2] == id {
			writes++
			if writes == 1 {
				authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-hidden-project", map[string]string{"name": "Unrelated change"}, ws, http.StatusOK)
			}
		}
	}))
	event := domain.RealtimeEvent{ID: "before-scope-change", Type: "project.updated", AggregateID: id, Payload: json.RawMessage("{}")}
	frame, handled, err := s.sharedEventFrame(r, event)
	defer frame.Close()
	if err != nil || !handled || !frame.Visible() || writes != 1 || proofs != 1 {
		t.Fatalf("frame not proved: writes=%d proofs=%d visible=%t err=%v", writes, proofs, frame.Visible(), err)
	}
	if err := frame.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	before, err := s.readEventAuthority(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.narrow_project_scope", key.ID, nil, func(data *domain.Bootstrap) error {
		for i := range data.APIKeys {
			if data.APIKeys[i].ID == key.ID {
				data.APIKeys[i].TeamIDs = []string{}
				return nil
			}
		}
		return errors.New("missing credential")
	}); err != nil {
		t.Fatal(err)
	}
	after, err := s.readEventAuthority(t.Context(), ws)
	if err != nil || before.epoch == after.epoch {
		t.Fatal("missing epoch advance", err)
	}
	current, gone, err := reader.RecordVersion(t.Context(), ws, target)
	if err != nil || gone || current != v {
		t.Fatal("scope change also edited project", err)
	}
	if err := frame.Validate(t.Context()); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatalf("unexpected scope result %v", err)
	}
	w := httptest.NewRecorder()
	if frame.WriteSSE(w, "") || w.Body.Len() != 0 {
		t.Fatal("queued project survived scope change")
	}
}

func TestProjectFrameProofFallbacks(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	s := &server{store: repo, realtime: newRealtimeHub()}
	ws := f.data.Workspace.URLKey
	const id = "scope-allowed-project"
	a, err := s.readEventAuthority(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	event := domain.RealtimeEvent{ID: "fallback-project", Type: "project.updated", AggregateID: id, Payload: json.RawMessage("{}")}
	src, err := s.BuildEventSource(t.Context(), ws, event)
	if err != nil {
		t.Fatal(err)
	}
	original := src.rules.projects[id]
	if original == nil {
		t.Fatal("missing project")
	}
	require := func(want bool, wantReads int) {
		t.Helper()
		calls := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { calls++ })
		ok, err := s.proveLiveProject(ctx, ws, src)
		if err != nil || ok != want || calls != wantReads {
			t.Fatalf("proof=%t reads=%d err=%v", ok, calls, err)
		}
	}
	require(true, 1)
	item := *original
	src.rules.projects[id] = &item
	item.DependencyIDs = []string{"scope-hidden-project"}
	require(false, 0)
	item = *original
	item.Name = strings.Repeat("a", store.ProjectEventProofBytes)
	require(false, 0)
	item = *original
	item.Name = "old image"
	require(false, 1)
	item = *original
	src.authzEpoch = a.epoch + "x"
	require(false, 1)
	src.authzEpoch = ""
	require(false, 0)
	src.authzEpoch = a.epoch
	src.event.Type = "project.deleted"
	require(false, 0)
}
