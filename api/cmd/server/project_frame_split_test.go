package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The fixture owns this workspace. Only its writer is open during cutover.
// Open the peer after the final scan so it starts with compact parents.
type frameSplitDeployment struct {
	writer *store.SQLiteStore
	change store.ProjectSplitChange
	held   bool
}

func (d *frameSplitDeployment) HoldProjectSplit(ctx context.Context, repo *store.SQLiteStore, change store.ProjectSplitChange) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if repo != d.writer || change != d.change || d.held {
		return nil, store.ErrConcurrentWrite
	}
	d.held = true
	return func() { d.held = false }, nil
}

func compactFrameProjects(t *testing.T, writer *store.SQLiteStore, ws, id string) {
	t.Helper()
	ctx := t.Context()
	d := &frameSplitDeployment{writer: writer}
	for phase := 0; phase < 5; phase++ {
		d.change = store.ProjectSplitChange{Workspace: ws, WorkspaceID: id, From: phase, To: phase}
		if phase == 2 || phase == 4 {
			run := writer.RunProjectCompactPass
			if phase == 2 {
				if err := writer.PrepareProjectSplitReads(ctx, ws, id); err != nil {
					t.Fatal(err)
				}
				run = writer.RunProjectSplitPass
			}
			pass, err := run(ctx, ws, id, 64, time.Millisecond, d)
			if err != nil || !pass.Exhausted {
				t.Fatalf("phase %d pass %+v: %v", phase, pass, err)
			}
		}
		d.change.To++
		advance := writer.AdvanceProjectSplit
		if phase >= 3 {
			advance = writer.AdvanceProjectSplitFinal
		}
		if err := advance(ctx, d.change, d); err != nil {
			t.Fatalf("phase %d transition: %v", phase, err)
		}
	}
}

func TestProjectFrameSplitLive(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	_, member := resourceAccessScaleJoin(t, f, "Split reader", idgen.New("split-reader-")+"@example.test", "member", "scope-public")
	const root, dep = "scope-project", "scope-allowed-project"
	ctx := t.Context()
	err := writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(ctx, f.data.Viewer)), ws, "test.split_frame", root, nil, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == root {
				data.Projects[i].Milestones = []domain.ProjectMilestone{{ID: "first", ProjectID: root, Name: "Child row"}}
				return nil
			}
		}
		return errors.New("missing project")
	})
	if err != nil {
		t.Fatal(err)
	}
	compactFrameProjects(t, writer, ws, id)
	reader := openScaleServerTestStore(t, config)
	if status, err := reader.ProjectSplitStatus(ctx, ws, id); err != nil || status != (store.ProjectSplitStatus{Phase: 5}) {
		t.Fatalf("peer phase %+v: %v", status, err)
	}
	s := &server{store: reader, realtime: newRealtimeHub()}
	r := scaleRequest(ws, member)
	r = r.WithContext(context.WithValue(r.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: id}))
	prior, err := s.readEventAuthority(ctx, ws)
	if err != nil || prior.epoch == "" {
		t.Fatal("authority", err)
	}
	policy, err := s.sharedEventPolicy(ctx, ws, prior.version)
	if err != nil {
		t.Fatal(err)
	}
	patch := func(project, summary string) {
		t.Helper()
		got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"summary": summary}, ws, http.StatusOK)
		if got.ID != project || got.Summary != summary {
			t.Fatal("summary patch failed")
		}
	}
	patch(root, "After cutover")
	event := domain.RealtimeEvent{ID: "split-live", Type: "project.updated", AggregateID: root, ClientID: "sent", Payload: json.RawMessage("{}")}
	t.Run("advanced", func(t *testing.T) {
		src, err := s.eventSourceForDelivery(ctx, ws, event, prior, policy)
		if err != nil {
			t.Fatal(err)
		}
		if !src.projectProof || len(src.projectRefs) != 2 || src.projectRefs[0].ID != dep || src.projectRefs[1].ID != "scope-hidden-project" {
			t.Fatalf("incomplete proof %+v", src.projectRefs)
		}
	})
	frame, handled, err := s.sharedEventFrame(r, event)
	defer frame.Close()
	if err != nil || !handled || !frame.Visible() {
		t.Fatalf("live frame handled=%v visible=%v err=%v", handled, frame.Visible(), err)
	}
	w := httptest.NewRecorder()
	if !frame.WriteSSE(w, "peer") {
		t.Fatal("write live frame")
	}
	_, data, ok := strings.Cut(w.Body.String(), "data: ")
	var got domain.RealtimeEvent
	if !ok || json.Unmarshal([]byte(data), &got) != nil || got.Type != event.Type || got.AggregateID != root || got.ClientID != event.ClientID {
		t.Fatalf("unexpected SSE type=%q aggregate=%q client=%q", got.Type, got.AggregateID, got.ClientID)
	}
	var body struct{ Entity domain.Project }
	p := &body.Entity
	if json.Unmarshal(got.Payload, &body) != nil || p.ID != root || p.Summary != "After cutover" ||
		len(p.Milestones) != 1 || p.Milestones[0].Name != "Child row" || !slices.Equal(p.TeamIDs, []string{"scope-public"}) || !slices.Equal(p.DependencyIDs, []string{dep}) {
		t.Fatal("missing child data or incorrect viewer scope")
	}
	patch(dep, "Dependency changed")
	if err := frame.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatalf("accepted changed dependency: %v", err)
	}
}
