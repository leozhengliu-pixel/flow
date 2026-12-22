package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIssueFrameAdvanceBeforeBuild(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	issues := f.host.URL + "/api/issue-records"
	create := func(t *testing.T, title string) domain.Issue {
		t.Helper()
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, issues, map[string]any{
			"teamId": team, "title": title, "priority": 2,
		}, ws, http.StatusCreated)
	}
	target := create(t, "Frame target")
	for _, kind := range []string{"issue.updated", "comment.created"} {
		t.Run(kind, func(t *testing.T) {
			_, member := resourceAccessScaleJoin(t, f, "Frame reader", idgen.New("frame-reader-")+"@example.test", "member", team)
			other := create(t, "Unrelated to "+kind)
			s := &server{store: repo, realtime: newRealtimeHub()}
			r := scaleRequest(ws, member)
			ctx := r.Context()
			before, err := s.readEventAuthority(ctx, ws)
			if err != nil || before.epoch == "" {
				t.Fatal("initial authority", err)
			}
			// Warm the policy and principal only. The first revision read selects
			// the delivery version, the second opens the cold source build.
			policy, err := s.sharedEventPolicy(ctx, ws, before.version)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.cachedEventAccess(ctx, policy, before, member.ID, nil); err != nil {
				t.Fatal(err)
			}
			event := domain.RealtimeEvent{ID: "advance-" + kind, Type: kind, AggregateID: target.ID, ActorID: f.data.Viewer.ID, Payload: json.RawMessage("{}")}
			if kind == "comment.created" {
				event.Payload = json.RawMessage(`{"commentId":"comment-advance"}`)
			}
			reads := 0
			inject := store.WithSQLStatementObserver(ctx, func(query string) {
				if !strings.Contains(query, "workspace_cache_revisions") || strings.Contains(query, "workspace_authz_epochs") {
					return
				}
				reads++
				if reads == 2 {
					updated := authRequest[domain.Issue](t, f.admin, http.MethodPatch, issues+"/"+other.ID, map[string]int{"priority": 1}, ws, http.StatusOK)
					if updated.ID != other.ID || updated.Priority == other.Priority {
						t.Fatal("unrelated write did not change priority")
					}
				}
			})
			frame, handled, err := s.sharedEventFrameOnce(r.WithContext(inject), event)
			defer frame.Close()
			now, readErr := s.readEventAuthority(ctx, ws)
			if readErr != nil || reads < 2 || now.epoch != before.epoch || now.version.WorkspaceID != before.version.WorkspaceID ||
				now.version.Metadata != before.version.Metadata || now.version.Issues <= before.version.Issues {
				t.Fatalf("expected only Issues to advance: reads=%d before=%+v now=%+v err=%v", reads, before, now, readErr)
			}
			if err != nil || !handled || !frame.Visible() || frame.noCursor || frame.id != event.ID {
				t.Fatalf("single delivery failed: handled=%t visible=%t reads=%d err=%v", handled, frame.Visible(), reads, err)
			}
			got, err := frame.Event()
			var payload struct {
				Entity    domain.Issue
				CommentID string
			}
			if err != nil || got.ID != event.ID || got.Type != kind || got.AggregateID != target.ID ||
				json.Unmarshal(got.Payload, &payload) != nil || payload.Entity.ID != target.ID || payload.Entity.Title != target.Title ||
				kind == "comment.created" && payload.CommentID != "comment-advance" {
				t.Fatalf("wrong projected event: %+v err=%v", got, err)
			}
			if err := frame.Validate(ctx); err != nil {
				t.Fatal(err)
			}
			// A successful live delivery cannot supply a newer image to an old
			// strict source key, including when the event is replayed.
			replay := context.WithValue(ctx, eventDeliverySuppressKey{}, true)
			for _, strict := range []context.Context{ctx, replay} {
				if src, err := s.eventSourceForAuthority(strict, ws, event, before); src != nil || !errors.Is(err, errRealtimeProjectionStale) {
					t.Fatalf("old version accepted: replay=%t err=%v", durableEventReplay(strict), err)
				}
			}
			if err := repo.RemoveMember(ctx, f.data.Workspace.ID, member.ID); err != nil {
				t.Fatal(err)
			}
			if err := frame.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
				t.Fatal("retained frame survived revocation", err)
			}
			w := httptest.NewRecorder()
			if frame.WriteSSE(w, "") || w.Body.Len() != 0 {
				t.Fatal("revoked frame wrote bytes or advanced the cursor")
			}
		})
	}
}
