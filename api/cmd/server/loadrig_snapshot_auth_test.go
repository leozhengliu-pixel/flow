//go:build loadtest

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type loadRigSnapshotTransport map[string]http.Handler

func (handlers loadRigSnapshotTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	handler := handlers[request.URL.Host]
	if handler == nil {
		return nil, errors.New("no load rig test handler for replica")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response.Result(), nil
}

func TestLoadRigRestoredFixtureAuthenticatesAcrossReplicas(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	seedPath := filepath.Join(t.TempDir(), "seed.db")
	seed, err := store.OpenSQLiteTestFixture(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	data := seed.Bootstrap()
	workspace := data.Workspace.URLKey
	session, token, err := seed.Login(t.Context(), "admin@example.test", "test-password")
	if err != nil {
		t.Fatal("fixture admin login failed")
	}
	admin := loadRigIdentity{ID: session.User.ID, Token: token, Role: "admin"}
	const seedHost = "seed.test"
	const seedBase = "http://" + seedHost
	seedTransport := loadRigSnapshotTransport{seedHost: newTestHandler(t, &server{store: seed})}
	seedClient := loadRigClient(admin, []string{seedBase}, seedTransport, 0)
	var secondTeam domain.Team
	code, err := loadRigCall(t.Context(), seedClient, http.MethodPost, seedBase+"/api/workspaces/"+workspace+"/teams", "",
		map[string]string{"name": "Load rig team", "key": "RIG"}, &secondTeam)
	if err != nil || code != http.StatusCreated || secondTeam.ID == "" {
		t.Fatalf("fixture team creation failed (HTTP %d)", code)
	}
	people, err := seed.SeedScalePrincipals(t.Context(), workspace, []string{data.Teams[0].ID, secondTeam.ID}, 4, false)
	if err != nil {
		t.Fatal("fixture reader seeding failed")
	}
	identities := []loadRigIdentity{admin}
	for _, person := range people {
		identities = append(identities, loadRigIdentity{ID: person.User.ID, Token: person.Token, Role: person.Role})
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(seedPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, run := range []string{"first-clone", "second-clone"} {
		t.Run(run, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "run.db")
			if err := os.WriteFile(path, snapshot, 0o600); err != nil {
				t.Fatal(err)
			}
			hosts := []string{"replica.test:8100", "replica.test:8101"}
			bases := make([]string, 0, len(hosts))
			transport := loadRigSnapshotTransport{}
			for _, host := range hosts {
				replica, err := store.OpenDatabase(store.DatabaseConfig{Driver: "sqlite", Path: path})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = replica.Close() })
				transport[host] = newTestHandler(t, &server{store: replica})
				bases = append(bases, "http://"+host)
			}

			for principal, identity := range identities {
				client := loadRigClient(identity, bases, transport, 0)
				for replica, base := range bases {
					var session domain.AuthSession
					code, err := loadRigCall(t.Context(), client, http.MethodGet, base+"/api/auth/session", "", nil, &session)
					if err != nil || code != http.StatusOK || session.User.ID != identity.ID {
						t.Fatalf("fixture principal %d failed to authenticate on replica %d (HTTP %d)", principal, replica, code)
					}
					code, err = loadRigCall(t.Context(), client, http.MethodGet, base+"/api/issues?limit=1", workspace, nil, nil)
					if err != nil || code != http.StatusOK {
						t.Fatalf("fixture principal %d failed to read issues on replica %d (HTTP %d)", principal, replica, code)
					}
				}
			}
		})
	}
}
