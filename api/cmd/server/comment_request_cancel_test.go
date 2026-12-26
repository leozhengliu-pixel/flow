package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestCommentRequestCancel(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, rows int
	}{
		{"before-create", http.StatusRequestTimeout, 0},
		{"after-commit", http.StatusCreated, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			repo := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			client, member := resourceAccessScaleJoin(t, f, "Commenter", idgen.New("comment-")+"@example.test", "member", team)
			target := authRequest[domain.Issue](t, client, http.MethodPost, f.host.URL+"/api/issue-records",
				map[string]any{"title": "Comment target", "teamId": team, "priority": 3}, ws, http.StatusCreated)

			reader := &scaleDatabase{config: config}
			defer reader.sqlDB(t).Close()
			read := func() commentAuthorityState {
				return readCommentAuthorityState(t, reader, ws, f.data.Workspace.ID, target.ID)
			}
			before := read()
			ctx := t.Context()
			var cancelBeforeCreate context.CancelFunc
			if tc.name == "before-create" {
				ctx, cancelBeforeCreate = context.WithCancel(ctx)
				defer cancelBeforeCreate()
			} else {
				ctx = receiptCancelAfterCommit(t, repo, "comment.created")
			}

			s := f.service
			mux := http.NewServeMux()
			entries := 0
			mux.HandleFunc("POST /api/issue-records/{id}/comments", s.issueRecordAlias(func(w http.ResponseWriter, r *http.Request) {
				entries++
				authorization, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
				if authorization == nil || authUser(r).ID != member.ID || r.PathValue("id") != target.ID || r.Context().Err() != nil {
					t.Fatal("expected a live, authorized member request for the target issue")
				}
				if cancelBeforeCreate != nil {
					cancelBeforeCreate()
				}
				s.createComment(w, r)
			}))
			api := s.limitAuthenticatedAPI(s.withHTTPCreateReceipts(mux, mux))
			handler := s.projectionGate.holdProjections(s.withColdMetadataRouteMux(mux, s.authenticate(api)))
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			const body = "Plain top level comment"
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records/"+target.ID+"/comments",
				strings.NewReader(`{"body":"`+body+`"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", ws)
			for _, cookie := range client.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			requestBodyBudget(markInteractiveWrites(handler)).ServeHTTP(w, r)
			if entries != 1 || ctx.Err() != context.Canceled {
				t.Errorf("comment entries=%d, context error=%v, want one entry and cancellation", entries, ctx.Err())
			}
			if w.Code != tc.status {
				t.Errorf("comment status=%d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			var saved domain.Comment
			if tc.rows == 1 && (json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.ID == "" ||
				saved.User.ID != member.ID || saved.Body != body || saved.ParentID != nil || saved.Version != 1) {
				t.Error("response does not contain the expected comment")
			}
			checkCommentAuthorityDelta(t, before, read(), member.ID, saved, tc.rows)
		})
	}
}
