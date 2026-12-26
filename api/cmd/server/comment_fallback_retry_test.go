package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestCommentFallbackEpochRetry(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, _ := f.join(t, "Commenter", "member", f.public)
	issue := f.issueOf(t, f.public)
	move := f.policyMoves(t)
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	inlineCollections(t, f, db, "project_repeated", "projects")
	fallback, moved, checks := false, false, 0
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if calledFrom(".checkCollections") {
			fallback = true
		}
		if fallback && !moved && calledFrom(".mutateBoundedIssueDiscussion") {
			moved = true
			move()
		}
		if calledFrom(".checkCommentEpoch") {
			checks++
		}
	})
	path := "/api/issue-records/" + issue + "/comments"
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+path, strings.NewReader(`{"body":"Once"}`))
	r.RequestURI = path
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", f.key)
	for _, cookie := range member.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	if !moved || checks == 0 || w.Code != http.StatusCreated {
		t.Fatalf("fallback=%t moved=%t epoch reads=%d status=%d body=%s", fallback, moved, checks, w.Code, w.Body)
	}
	data := f.bootstrap(t)
	comments := data.Comments[issue]
	if len(comments) != 1 || comments[0].Body != "Once" {
		t.Fatalf("comments=%d", len(comments))
	}
	notices := 0
	for _, n := range data.Notifications {
		if n.CommentID == comments[0].ID && n.RecipientID == f.data.Viewer.ID {
			notices += n.OccurrenceCount
		}
	}
	if notices != 1 {
		t.Fatalf("notice occurrences=%d", notices)
	}
}
