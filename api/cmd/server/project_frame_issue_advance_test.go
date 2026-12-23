package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestProjectFrameIssueAdvanceBeforeBuild(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	_, member := resourceAccessScaleJoin(t, f, "Project reader", idgen.New("issue-advance-")+"@example.test", "member", "scope-public")
	issues := f.host.URL + "/api/issue-records"
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, issues, map[string]any{
		"teamId": f.data.Teams[0].ID, "title": "Unrelated issue", "priority": 2,
	}, ws, http.StatusCreated)

	s := &server{store: repo, realtime: newRealtimeHub()}
	r := scaleRequest(ws, member)
	ctx := r.Context()
	before, err := s.readEventAuthority(ctx, ws)
	if err != nil || before.epoch == "" {
		t.Fatal("initial authority", err)
	}
	policy, err := s.sharedEventPolicy(ctx, ws, before.version)
	if err != nil {
		t.Fatal(err)
	}
	access, err := s.cachedDeliveryAccess(ctx, policy, before, member.ID, nil, liveProjectAccess)
	if err != nil {
		t.Fatal(err)
	}

	// Commit between selecting the viewer's policy and the first source read.
	updated := authRequest[domain.Issue](t, f.admin, http.MethodPatch, issues+"/"+issue.ID, map[string]int{"priority": 1}, ws, http.StatusOK)
	if updated.ID != issue.ID || updated.Project != nil || updated.Priority == issue.Priority {
		t.Fatal("expected an unrelated issue priority change")
	}
	now, err := s.readEventAuthority(ctx, ws)
	if err != nil || now.epoch != before.epoch || now.version.WorkspaceID != before.version.WorkspaceID ||
		now.version.Metadata != before.version.Metadata || now.version.Issues <= before.version.Issues {
		t.Fatalf("expected only Issues to advance: before=%+v now=%+v err=%v", before, now, err)
	}

	const root, public, private = "scope-project", "scope-allowed-project", "scope-hidden-project"
	event := domain.RealtimeEvent{ID: "issue-advance", Type: "project.updated", AggregateID: root, Payload: json.RawMessage("{}")}
	calls := 0
	measured := store.WithSQLStatementObserver(ctx, func(string) { calls++ })
	src, err := s.eventSourceForDelivery(measured, ws, event, before, policy)
	if err != nil {
		t.Fatal("unrelated issue invalidated live project build", err)
	}
	if !src.projectProof || src.version != before.version || calls != 3 {
		t.Fatalf("expected source version, root and dependency reads: proof=%t version=%+v SQL=%d", src.projectProof, src.version, calls)
	}
	frame, err := ProjectEvent(ctx, src, access)
	defer frame.Close()
	if err != nil || !frame.Visible() {
		t.Fatal("missing project frame", err)
	}
	got, err := frame.Event()
	var body struct{ Entity domain.Project }
	if err != nil || got.ID != event.ID || got.Type != event.Type || got.AggregateID != root ||
		json.Unmarshal(got.Payload, &body) != nil || body.Entity.ID != root ||
		!slices.Equal(body.Entity.DependencyIDs, []string{public}) || !slices.Equal(body.Entity.TeamIDs, []string{"scope-public"}) {
		t.Fatalf("wrong member projection: %s err=%v", got.Payload, err)
	}
	if err := frame.Validate(measured); err != nil || calls != 4 {
		t.Fatalf("expected one final check: SQL=%d err=%v", calls-3, err)
	}

	// Only one dependency is visible, but both versions must still be checked.
	if len(src.projectRefs) != 2 || src.projectRefs[0].ID != public || src.projectRefs[1].ID != private {
		t.Fatalf("incomplete dependency proof: %+v", src.projectRefs)
	}
	for i, ref := range src.projectRefs {
		changed := *src
		changed.projectRefs = slices.Clone(src.projectRefs)
		changed.projectRefs[i].Version++
		if err := s.validateEventProjection(ctx, &changed, access); !errors.Is(err, errRealtimeProjectionStale) {
			t.Fatalf("accepted mismatched dependency %s: %v", ref.ID, err)
		}
	}

	// The same event must not reuse the live proof for replay or summary.
	replay := context.WithValue(ctx, eventDeliverySuppressKey{}, true)
	if _, err := s.eventSourceForDelivery(replay, ws, event, before, policy); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("replay accepted a stale source", err)
	}
	r.Header.Set("X-Flow-Sync", "summary")
	if !s.negotiatedSummaryRequest(r) || ordinaryProjectDelivery(r, event, true) {
		t.Fatal("summary selected live project delivery")
	}
	if _, err := s.eventSourceForAuthority(ctx, ws, event, before); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("strict source accepted a stale revision", err)
	}

	// One advancing counter cannot compensate for the other moving backwards.
	ahead := before
	ahead.version.Metadata++
	if _, err := s.eventSourceForDelivery(ctx, ws, event, ahead, policy); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("metadata regression accepted", err)
	}
	ahead = now
	ahead.version.Metadata--
	ahead.version.Issues++
	if _, err := s.eventSourceForDelivery(ctx, ws, event, ahead, policy); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("issue regression accepted", err)
	}

	if err := repo.RemoveMember(ctx, f.data.Workspace.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	if err := frame.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("removed member retained project access", err)
	}
	event.ID = "issue-advance-after-removal"
	if _, err := s.eventSourceForDelivery(ctx, ws, event, before, policy); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("new build accepted old authorization", err)
	}
}
