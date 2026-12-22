//go:build loadtest

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

var loadRigEnableProbes = flag.Bool("loadrig.probes", false, "observe delivery, derived reads and access changes on a fresh load rig database")

// This is run between copying the seed and starting the two replicas. The
// reusable seed is never edited. A second setup on the same run DB fails.
func TestLoadRigPrepareProbes(t *testing.T) {
	if !*loadRigEnableProbes {
		t.Skip("only run when starting a disposable probe database")
	}
	config := loadRigDatabaseConfig(t)
	u, err := url.Parse(config.URL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "mysql") || !net.ParseIP(u.Hostname()).IsLoopback() || u.Path != "/flow_run" || config.Driver != u.Scheme {
		t.Fatal("probes require a local load rig run database")
	}
	raw, err := os.ReadFile(os.Getenv("FLOW_LOADRIG_FIXTURE"))
	var fixture loadRigFixture
	if err != nil || json.Unmarshal(raw, &fixture) != nil || fixture.Workspace != loadRigWorkspace || len(fixture.Issues) == 0 {
		t.Fatal("missing load rig fixture")
	}
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal("could not open the probe database")
	}
	defer repo.Close()
	loadRigSeedChat(t, repo, fixture)
}

func loadRigSeedChat(t *testing.T, repo *store.SQLiteStore, fixture loadRigFixture) {
	t.Helper()
	ctx := t.Context()
	id, err := repo.WorkspaceIDForKey(ctx, loadRigWorkspace)
	if err != nil || id == "" || id != fixture.WorkspaceID {
		t.Fatal("wrong fixture workspace")
	}
	user, err := repo.AuthenticateSession(ctx, fixture.Admin.Token)
	if err != nil || user.ID != fixture.Admin.ID || user.Email != "admin@example.test" {
		t.Fatal("wrong fixture user")
	}
	role, status, err := repo.WorkspaceRole(ctx, id, user.ID)
	if err != nil || status != "active" || !workspaceAdminRole(role) {
		t.Fatal("missing fixture admin")
	}
	if _, err := repo.ChatIntegration(ctx, loadRigWorkspace, "lark"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("expected a fresh run database without a provider connection")
	}
	item := domain.ChatIntegrationRecord{WorkspaceKey: loadRigWorkspace, ConnectionID: loadRigChatID, Provider: "lark", AppID: loadRigChatApp, Name: "Load rig", Connected: true}
	s := &server{store: repo}
	if _, err := s.writeChatConnection(workspaceFixtureContext(ctx), item, user.ID, "connected", "", ""); err != nil {
		t.Fatalf("install display row: %v", err)
	}
	if err := repo.PutChatIntegration(ctx, item); err != nil {
		t.Fatalf("install fake chat provider: %v", err)
	}
}

func TestLoadRigDeliveryProbe(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "probe.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	session, token, err := repo.Login(t.Context(), "admin@example.test", "test-password")
	if err != nil {
		t.Fatal("fixture login")
	}
	data := repo.Bootstrap()
	loadRigSeedChat(t, repo, loadRigFixture{WorkspaceID: data.Workspace.ID, Admin: loadRigIdentity{ID: session.User.ID, Token: token}})
	s := &server{store: repo}
	newTestHandler(t, s)
	old := loadRigReplica.Swap(s)
	t.Cleanup(func() { loadRigReplica.Store(old) })
	for _, test := range []struct {
		name, remote, path, workspace, cookie string
		status                                int
	}{
		{"not-local", "192.0.2.1:88", loadRigDeliveryPath, loadRigWorkspace, token, 404},
		{"wrong-workspace", "127.0.0.1:88", loadRigDeliveryPath, "other", token, 404},
		{"injected-id", "127.0.0.1:88", loadRigDeliveryPath + "?id=other", loadRigWorkspace, token, 404},
		{"signed-out", "127.0.0.1:88", loadRigDeliveryPath, loadRigWorkspace, "", 401},
		{"delivery", "127.0.0.1:88", loadRigDeliveryPath, loadRigWorkspace, token, 204},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, test.path, nil)
			r.RemoteAddr = test.remote
			r.Host = "127.0.0.1:9000"
			r.Header.Set("X-Workspace-Key", test.workspace)
			if test.cookie != "" {
				r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: test.cookie})
			}
			w := httptest.NewRecorder()
			loadRigDelivery(w, r)
			if w.Code != test.status {
				t.Fatalf("status %d, want %d", w.Code, test.status)
			}
		})
	}
}
