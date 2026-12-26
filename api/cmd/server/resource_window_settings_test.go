package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestResourceWindowSettingsChanges(t *testing.T) {
	db := newScaleDatabase(t)
	s := &server{store: db.repo}
	viewer, other := db.users[0], db.users[1]
	head := func() int64 {
		t.Helper()
		h, err := db.repo.WorkspaceChangeHeadByID(t.Context(), db.workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	save := func(user domain.User) {
		t.Helper()
		err := db.repo.MutateUserSettings(store.ContextWithActor(t.Context(), user), db.key, user.ID, map[string]string{"language": "en"}, func(data *domain.Bootstrap) error {
			settings := data.UserSettings[user.ID]
			settings.UserID, settings.Language, settings.UpdatedAt = user.ID, "en", time.Now().UTC()
			data.UserSettings[user.ID] = settings
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	const optIn = "&settings=1"
	var duringRead func()
	read := func(after int64, option string, wantReads int) *httptest.ResponseRecorder {
		t.Helper()
		heads, reads := 0, 0
		ctx := context.WithValue(t.Context(), authUserContextKey{}, viewer)
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.Contains(query, "SELECT head FROM workspace_event_seq ") {
				heads++
			}
			if strings.Contains(query, "FROM domain_events ") {
				reads++
				if duringRead != nil {
					duringRead()
				}
			}
		})
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/sync/changes?surface=resource-window&after="+strconv.FormatInt(after, 10)+option, nil)
		r.Header.Set("X-Workspace-Key", db.key)
		r, release := beginRequestResourceReads(r)
		defer release()
		w := httptest.NewRecorder()
		s.syncChanges(w, r)
		if heads != 1 || reads != wantReads {
			t.Fatalf("head/event statements = %d/%d, want 1/%d", heads, reads, wantReads)
		}
		return w
	}
	check := func(after int64, option string, reads int, reset, own bool) {
		t.Helper()
		want := strconv.FormatInt(head(), 10)
		w := read(after, option, reads)
		var page struct {
			syncV2ChangesResponse
			ViewerSettingsChanged *bool `json:"viewerSettingsChanged"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Next != want || page.Head != want ||
			page.AuthzEpoch == "" || page.HasMore || len(page.Transactions) != 0 || page.ResyncRequired != reset ||
			(page.ViewerSettingsChanged != nil) != own || own && !*page.ViewerSettingsChanged {
			t.Fatalf("after %d, head %s, reset=%t own=%t: %d %.300s", after, want, reset, own, w.Code, w.Body)
		}
	}

	start := head()
	check(start, optIn, 0, false, false)
	check(start+1, optIn, 0, true, false)
	save(other)
	check(start, optIn, 1, false, false)
	beforeOwn := head()
	save(viewer)
	check(beforeOwn, "", 0, true, false)
	check(beforeOwn, optIn, 1, false, true)
	check(start, optIn, 1, false, true)

	// Check the stored patch of both members, including a mixed interval.
	patch := func(seq int64, payload string) {
		t.Helper()
		metadataReloadSourceExec(t, db, "UPDATE domain_events SET payload=? WHERE workspace_id=? AND seq=?", []byte(payload), db.workspaceID, seq)
	}
	patch(beforeOwn, `{"username":"member"}`)
	check(start, optIn, 1, true, false)
	check(beforeOwn, optIn, 1, false, true)
	for _, payload := range []string{
		`{"username":"viewer"}`, `{"timezone":"UTC","jobTitle":"Designer"}`, `{"unknown":true}`,
		"", "null", "[]", "{}", "{", `{"timezone":"` + strings.Repeat("a", 1024) + `"}`,
	} {
		patch(head(), payload)
		check(beforeOwn, optIn, 1, true, false)
	}
	patch(head(), `{"timezone":"Pacific/Auckland","feedLastSeenTime":"2026-12-24T12:00:00Z"}`)
	check(beforeOwn, optIn, 1, false, true)

	// A settings save committed after the head read belongs to the following page.
	previous := head()
	save(other)
	bound := head()
	duringRead = func() { save(viewer) }
	check(previous, optIn, 1, false, false)
	duringRead = nil
	check(bound, optIn, 1, false, true)

	save(other)
	for _, kind := range []string{"document.updated", "workspace_member.updated", "unknown"} {
		metadataReloadSourceExec(t, db, "UPDATE domain_events SET event_type=? WHERE workspace_id=? AND seq=?", kind, db.workspaceID, head())
		check(bound, optIn, 1, true, false)
	}
	start = head()
	for range 32 {
		save(other)
	}
	check(start, optIn, 1, false, false)
	save(viewer)
	check(start, optIn, 0, true, false)
	metadataReloadSourceExec(t, db, "DELETE FROM domain_events WHERE workspace_id=? AND seq=?", db.workspaceID, start+3)
	check(start+1, optIn, 1, true, false)

	duringRead = func() {
		metadataReloadSourceExec(t, db, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", db.workspaceID)
	}
	if w := read(head()-1, optIn, 1); w.Code != http.StatusForbidden {
		t.Fatalf("access changed during settings scan: got %d", w.Code)
	}
}
