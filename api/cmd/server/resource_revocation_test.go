package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Document and project history handlers check visibility inside their own
// snapshot. They may return busy once. Both responses must be errors without
// resource data and the fresh request must refuse access.
func TestResourceRevocationDuringRead(t *testing.T) {
	f := newEpochMoveFixture(t)
	reader, viewer := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Resource reader", idgen.New("reader")+"@example.com", "member", "scope-public", "scope-private")
	check := func(t *testing.T, token, path, marker string, allowBusy bool, revoke func()) {
		t.Helper()
		// Locate the final live policy check on a warm read.
		f.read(t, reader, token, path, nil)
		before, last := f.read(t, reader, token, path, nil)
		if before.Code != http.StatusOK || !strings.Contains(before.Body.String(), marker) || last == 0 {
			t.Fatalf("initial read returned %d with %d policy checks", before.Code, last)
		}
		revoked := false
		during, _ := f.read(t, reader, token, path, func(n int) {
			if n == last {
				revoke()
				revoked = true
			}
		})
		if !revoked {
			t.Fatal("missed policy check")
		}
		after, _ := f.read(t, reader, token, path, nil)
		t.Logf("during revocation %d, next read %d", during.Code, after.Code)
		for _, w := range []*httptest.ResponseRecorder{during, after} {
			switch w.Code {
			case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			case http.StatusServiceUnavailable:
				if !allowBusy || w != during || w.Header().Get("Retry-After") != "2" {
					t.Error("unexpected retry during or after revocation")
				}
			default:
				t.Errorf("unexpected response %d", w.Code)
			}
			var fields map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil || fields["error"] == "" || strings.Contains(w.Body.String(), marker) {
				t.Errorf("expected only an error envelope for status %d", w.Code)
			}
			for name := range fields {
				switch name {
				case "error", "code", "type", "requestId":
				default:
					t.Errorf("unexpected response field %q", name)
				}
			}
		}
	}
	t.Run("key", func(t *testing.T) {
		key := authRequest[struct {
			Key    domain.APIKey
			Secret string
		}](t, reader, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Reader", "scopes": []string{"read"}, "teamIds": []string{"scope-public"}}, f.workspace, http.StatusCreated)
		check(t, key.Secret, "/api/teams/scope-public", "scope-public", false, func() {
			authRequest[struct{}](t, reader, http.MethodDelete, f.host.URL+"/api/api-keys/"+key.Key.ID, nil, f.workspace, http.StatusNoContent)
		})
	})
	t.Run("document", func(t *testing.T) {
		doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Shared with reader"}, f.workspace, http.StatusCreated)
		path := "/api/documents/" + doc.ID
		setGrants := func(grants []map[string]string) {
			authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, f.host.URL+path+"/permissions", map[string]any{"permissions": grants}, f.workspace, http.StatusOK)
		}
		setGrants([]map[string]string{{"subjectType": "user", "subjectId": viewer.ID, "role": "viewer"}})
		check(t, "", path, doc.ID, true, func() { setGrants([]map[string]string{}) })
	})
	for _, tc := range []struct{ name, path, marker string }{
		{"team", "/api/teams/scope-private", "scope-private"},
		{"progress", "/api/projects/scope-hidden-project/progress-history", "issueCountHistory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, "", tc.path, tc.marker, tc.name == "progress", func() {
				if err := f.repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", viewer.ID, "member", false); err != nil {
					t.Fatal(err)
				}
			})
			if err := f.repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", viewer.ID, "member", true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
