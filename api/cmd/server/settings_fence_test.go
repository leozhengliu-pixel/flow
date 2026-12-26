package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestSettingsFenceHTTP(t *testing.T) {
	f := newDiscussionLagFixture(t)
	const path = "/api/account/settings"
	// Write the initial row on a peer and leave the answering copy behind.
	authRequest[domain.UserSettings](t, f.member, http.MethodPatch, f.host.URL+path,
		map[string]any{"language": "fr", "interfaceTheme": "light"}, f.workspace, http.StatusOK)
	var moves int
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(q, "LEFT JOIN auth_sessions s") {
			moves++
			role := "admin"
			if moves%2 == 0 {
				role = "member"
			}
			if err := f.writer.UpdateMemberRole(t.Context(), f.workspaceID, f.other.ID, role); err != nil {
				t.Error(err)
			}
		}
	})
	w := f.send(ctx, http.MethodPatch, path, `{"interfaceTheme":"dark","expectedInterfaceTheme":"light"}`)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || moves != 2 {
		t.Fatalf("policy moves=%d status=%d retry=%q", moves, w.Code, w.Header().Get("Retry-After"))
	}
	w = f.send(t.Context(), http.MethodPatch, path, `{"interfaceTheme":"dark","expectedInterfaceTheme":"light"}`)
	if w.Code != http.StatusOK || f.reloads.Load() != 0 || f.lock.calls.Load() != 0 {
		t.Fatalf("status=%d reloads=%d locks=%d", w.Code, f.reloads.Load(), f.lock.calls.Load())
	}
	var got domain.UserSettings
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Language != "fr" || got.InterfaceTheme != "dark" {
		t.Fatal("response omitted a committed edit")
	}
	savedVersion, savedUpdatedAt := got.PersonalSettingsVersion, got.UpdatedAt
	for _, body := range []string{
		`{"interfaceTheme":"system","expectedInterfaceTheme":"light"}`,
		`{"InterfaceTheme":"system","ExpectedInterfaceTheme":"light"}`,
	} {
		w = f.send(t.Context(), http.MethodPatch, path, body)
		got = domain.UserSettings{}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.InterfaceTheme != "dark" {
			t.Fatalf("conditional update %s returned stale theme: status=%d theme=%q", body, w.Code, got.InterfaceTheme)
		}
	}
	// Protected fields in any case are normalized and ignored on the fenced path.
	w = f.send(t.Context(), http.MethodPatch, path, `{"CommitSigningKey":{"name":"forged"},"UserId":"usr_other","PersonalSettingsVersion":99,"UpdatedAt":"2020-01-01T00:00:00Z"}`)
	got = domain.UserSettings{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.CommitSigningKey != nil || got.UserID != f.actor.ID || got.PersonalSettingsVersion != savedVersion || !got.UpdatedAt.Equal(savedUpdatedAt) || f.reloads.Load() != 0 || f.lock.calls.Load() != 0 {
		t.Fatalf("protected fields changed: status=%d got=%+v reloads=%d locks=%d", w.Code, got, f.reloads.Load(), f.lock.calls.Load())
	}
	// Duplicate spellings are rejected before writing.
	for _, patch := range []string{`{"CommitSigningKey":{},"commitSigningKey":{}}`, `{"expectedInterfaceTheme":"dark","ExpectedInterfaceTheme":"light"}`} {
		if w := f.send(t.Context(), http.MethodPatch, path, patch); w.Code != http.StatusBadRequest {
			t.Fatalf("duplicate field %s status=%d", patch, w.Code)
		}
	}
	// Restore the ordinary verified refresh only for the immediate GET.
	f.peer.reloadWorkspaceFn = nil
	req := httptest.NewRequest(http.MethodGet, f.host.URL+path, nil)
	for _, cookie := range f.member.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w = httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	got = domain.UserSettings{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Language != "fr" || got.InterfaceTheme != "dark" {
		t.Fatalf("next read status=%d language=%q theme=%q", w.Code, got.Language, got.InterfaceTheme)
	}
	w = f.send(t.Context(), http.MethodGet, path, "")
	got = domain.UserSettings{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.InterfaceTheme != "dark" {
		t.Fatal("workspace read omitted the saved theme")
	}
	// Duplicate username spellings are rejected before taking the workspace lock.
	if w := f.send(t.Context(), http.MethodPatch, path, `{"Username":"one","username":"two"}`); w.Code != http.StatusBadRequest || f.lock.calls.Load() != 0 {
		t.Fatalf("duplicate username status=%d locks=%d", w.Code, f.lock.calls.Load())
	}
	// Username edits in any case bypass the fenced path and still enforce validation.
	if w := f.send(t.Context(), http.MethodPatch, path, `{"Username":"bad name"}`); w.Code == http.StatusOK || f.lock.calls.Load() == 0 {
		t.Fatalf("noncanonical username stayed on fenced path: status=%d locks=%d", w.Code, f.lock.calls.Load())
	}
	f.reader.SetWorkspaceCoordinator(f.peer.coordinator)
	for _, patch := range []string{`{"Username":"bad name"}`, `{"USERNAME":"bad name"}`} {
		if w := f.send(t.Context(), http.MethodPatch, path, patch); w.Code != http.StatusBadRequest {
			t.Fatalf("username field %s status=%d", patch, w.Code)
		}
	}
}

func TestSettingsFenceSeenTime(t *testing.T) {
	f := newDiscussionLagFixture(t)
	const path = "/api/account/settings"
	const newest = "2026-01-01T12:00:00.000000001Z"
	authRequest[domain.UserSettings](t, f.member, http.MethodPatch, f.host.URL+path, map[string]string{"feedLastSeenTime": newest}, f.workspace, http.StatusOK)
	for _, body := range []string{
		`{"language":"fr","feedLastSeenTime":"2026-01-01T13:00:00+01:00"}`,
		`{"language":"fr","feedLastSeenTime":""}`,
		`{"language":"fr","feedLastSeenTime":"bad"}`,
		`{"language":"fr","FEEDLASTSEENTIME":"2025-12-31T00:00:00Z"}`,
	} {
		w := f.send(t.Context(), http.MethodPatch, path, body)
		var got domain.UserSettings
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.FeedLastSeenTime != newest || got.Language != "fr" {
			t.Fatalf("mixed edit %s status=%d seen=%q language=%q", body, w.Code, got.FeedLastSeenTime, got.Language)
		}
	}
}

func TestSettingsFenceSeenAdmission(t *testing.T) {
	if routeWriteModes["POST /api/pulse/seen"] != nil {
		t.Fatal("Pulse seen must retain installed authorization")
	}
	if rule := routeWriteModes["PATCH /api/account/settings"]; rule == nil || rule.keys {
		t.Fatal("personal settings admission requires a session")
	}
}
