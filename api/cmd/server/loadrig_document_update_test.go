//go:build loadtest

package main

import (
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Fixture documents are owned by their creator, so team members only view
// them. The document.update operation must send its edits with a session that
// may edit, or the load rig measures correct 403 refusals as route errors.
func TestLoadRigDocumentUpdateUsesEditorSession(t *testing.T) {
	var mu sync.Mutex
	var sessions []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/documents/") {
			cookie, _ := r.Cookie(sessionCookieName)
			mu.Lock()
			if cookie != nil {
				sessions = append(sessions, cookie.Value)
			} else {
				sessions = append(sessions, "")
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	var update loadRigOp
	for _, op := range loadRigOps() {
		if op.name == "document.update" {
			update = op
		}
	}
	if update.run == nil {
		t.Fatal("document.update operation is missing")
	}
	bases := []string{server.URL}
	admin := loadRigIdentity{ID: "admin", Token: "admin-session", Role: "admin"}
	d := &loadRigDriver{fixture: loadRigFixture{Workspace: "test-workspace", Admin: admin}, bases: bases, stats: map[string]*loadRigOpStats{},
		admin: loadRigClient(admin, bases, http.DefaultTransport, 0)}
	documents := []loadRigRef{{ID: "document_load_0000", TeamID: "team-a"}}
	for _, identity := range []loadRigIdentity{
		{ID: "member", Token: "member-session", Role: "member", TeamIDs: []string{"team-a"}},
		{ID: "owner", Token: "owner-session", Role: "owner", TeamIDs: []string{"team-a"}},
	} {
		vu := &loadRigVU{identity: identity, client: loadRigClient(identity, bases, http.DefaultTransport, 0), base: server.URL,
			documents: documents, random: rand.New(rand.NewPCG(1, 2)), member: true}
		update.run(t.Context(), d, vu)
	}
	if want := []string{"admin-session", "owner-session"}; strings.Join(sessions, ",") != strings.Join(want, ",") {
		t.Fatalf("document.update sessions = %q, want %q (members are viewers of fixture documents)", sessions, want)
	}
}
