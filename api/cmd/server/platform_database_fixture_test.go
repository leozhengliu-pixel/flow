package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func platformDatabaseFixtureScaleDatabaseConfig(t *testing.T) store.DatabaseConfig {
	t.Helper()
	driver, databaseURL := os.Getenv("FLOW_TEST_DATABASE_DRIVER"), os.Getenv("FLOW_TEST_DATABASE_URL")
	if (driver == "") != (databaseURL == "") {
		t.Fatal("P03 external database tests require both FLOW_TEST_DATABASE_DRIVER and FLOW_TEST_DATABASE_URL")
	}
	if driver != "" && driver != "sqlite" && driver != "mysql" && driver != "postgres" && driver != "postgresql" {
		t.Fatalf("P03 external database driver %q is unsupported", driver)
	}
	config := store.DatabaseConfig{Driver: driver, URL: databaseURL, MaxOpenConns: 4}
	if driver == "" {
		config.Driver, config.Path = "sqlite", filepath.Join(t.TempDir(), "p03.db")
	} else if driver == "sqlite" {
		config.Path = databaseURL
	}
	return config
}

type scaleFixtureResources struct {
	repo       *store.SQLiteStore
	stopServer func() error
	workspaces []string
	users      []domain.User
	appUsers   []struct{ workspace, id string }
}

type scalePlatformFixture struct {
	platformFixture
	resources *scaleFixtureResources
}

func scaleRetryWrite(ctx context.Context, write func() error) error {
	// Credential telemetry can write while a fixture installs or removes apps.
	for attempt := 0; ; attempt++ {
		err := write()
		if !errors.Is(err, store.ErrConcurrentWrite) || attempt == 4 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func platformDatabaseFixtureScaleTrackResources(t *testing.T, repo *store.SQLiteStore) *scaleFixtureResources {
	t.Helper()
	resources := &scaleFixtureResources{repo: repo}
	t.Cleanup(func() {
		if resources.stopServer != nil {
			if err := resources.stopServer(); err != nil {
				t.Errorf("shut down fixture server before cleanup: %v", err)
				return
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := repo.DrainCredentialActivity(ctx)
		cancel()
		if err != nil {
			t.Errorf("drain credential activity before cleanup: %v", err)
			return
		}
		run := func(timeout time.Duration, cleanup func(context.Context) error) error {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			ctx = workspaceFixtureContext(ctx)
			ctx, finish := beginMetadataOutputReads(ctx)
			defer finish()
			return cleanup(ctx)
		}
		for _, app := range resources.appUsers {
			if err := run(time.Minute, func(ctx context.Context) error {
				return scaleRetryWrite(ctx, func() error { return repo.ErasePersonFromWorkspace(ctx, app.workspace, app.id) })
			}); err != nil {
				t.Errorf("clean up owned application membership: %v", err)
			}
			if err := run(time.Minute, func(ctx context.Context) error { return repo.EraseAccount(ctx, app.id) }); err != nil {
				t.Errorf("clean up owned application account: %v", err)
			}
		}
		for i := len(resources.workspaces) - 1; i >= 0; i-- {
			workspace := resources.workspaces[i]
			// Large fixtures purge many batches under -race. Account cleanup
			// still has its own deadline, even when a workspace purge fails.
			if err := run(5*time.Minute, func(ctx context.Context) error { return repo.DeleteWorkspace(ctx, workspace) }); err != nil {
				t.Errorf("clean up owned workspace %s: %v", workspace, err)
			}
		}
		for _, user := range resources.users {
			if err := run(time.Minute, func(ctx context.Context) error { return repo.EraseAccount(ctx, user.ID) }); err != nil {
				t.Errorf("clean up owned account %s: %v", user.ID, err)
			}
		}
	})
	return resources
}

func scaleCreateFixture(t *testing.T, repo *store.SQLiteStore, service *server, host *httptest.Server) scalePlatformFixture {
	t.Helper()
	resources := platformDatabaseFixtureScaleTrackResources(t, repo)
	resources.stopServer = func() error {
		service.drainHTTP(host.Config)
		host.Close()
		ctx, cancel := context.WithTimeout(context.Background(), httpDrainTimeout)
		defer cancel()
		return service.Shutdown(ctx)
	}
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	admin, user := platformDatabaseFixtureScaleRegisteredClient(t, resources, host.URL, "P03 owner", idgen.New("scale-p03-owner-")+"@example.test")
	data, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), user), "P03 isolated", idgen.New("scale-p03-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	resources.workspaces = append(resources.workspaces, data.Workspace.URLKey)
	return scalePlatformFixture{platformFixture{repo, service, host, admin, data}, resources}
}

func (resources *scaleFixtureResources) registerUser(t *testing.T, name, email, password string) domain.User {
	t.Helper()
	// Register and verify the identity before any client needs a session.
	user, token, err := resources.repo.Register(t.Context(), name, email, password)
	if err != nil {
		t.Fatal(err)
	}
	resources.users = append(resources.users, user)
	if err := resources.repo.VerifyEmail(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	return user
}

func platformDatabaseFixtureScaleRegisteredClient(t *testing.T, resources *scaleFixtureResources, baseURL, name, email string) (*http.Client, domain.User) {
	t.Helper()
	const password = "p03-fixture-password"
	user := resources.registerUser(t, name, email, password)
	client := authClient(t)
	authRequest[domain.AuthSession](t, client, http.MethodPost, baseURL+"/api/auth/login", map[string]string{"email": email, "password": password}, "", http.StatusOK)
	return client, user
}

func TestScaleFixturePreservesExistingAccountPlatformDatabaseFixture(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			resources := platformDatabaseFixtureScaleTrackResources(t, repo)
			const password = "unrelated-existing-password"
			user, token, err := repo.Register(t.Context(), "Existing account", idgen.New("p03-existing-")+"@example.test", password)
			if err != nil {
				t.Fatal(err)
			}
			resources.users = append(resources.users, user)
			if err := repo.VerifyEmail(t.Context(), token); err != nil {
				t.Fatal(err)
			}
			user.EmailVerified = true
			data, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), user), "Existing workspace", idgen.New("p03-existing-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			resources.workspaces = append(resources.workspaces, data.Workspace.URLKey)
			var owned scalePlatformFixture
			workerSawWorkspace := make(chan bool, 1)
			t.Run("isolated-fixture", func(t *testing.T) {
				owned = resourceAccessScaleFixture(t, repo)
				if owned.data.Viewer.ID == user.ID || owned.data.Workspace.URLKey == data.Workspace.URLKey {
					t.Fatal("fixture reused existing identity or workspace")
				}
				authRequest[domain.Bootstrap](t, owned.admin, http.MethodGet, owned.host.URL+"/api/bootstrap", nil, owned.data.Workspace.URLKey, http.StatusOK)
				if !owned.service.goBackground(func(ctx context.Context) {
					<-ctx.Done()
					workerSawWorkspace <- repo.HasWorkspace(owned.data.Workspace.URLKey)
				}) {
					t.Fatal("fixture worker did not start")
				}
			})
			select {
			case present := <-workerSawWorkspace:
				if !present {
					t.Fatal("fixture erased its workspace before joining the server worker")
				}
			default:
				t.Fatal("fixture cleanup returned before joining the server worker")
			}
			if repo.HasWorkspace(owned.data.Workspace.URLKey) {
				t.Fatal("owned workspace was not cleaned up")
			}
			if _, _, err := repo.Login(t.Context(), owned.data.Viewer.Email, "p03-fixture-password"); err == nil {
				t.Fatal("owned account can still sign in after cleanup")
			}
			if session, _, err := repo.Login(t.Context(), user.Email, password); err != nil || session.User.ID != user.ID {
				t.Fatalf("fixture changed existing credentials: %v", err)
			}
			if preserved, ok := repo.BootstrapFor(data.Workspace.URLKey); !ok || preserved.Workspace.Name != data.Workspace.Name {
				t.Fatal("fixture removed or changed existing workspace")
			}
		})
	}
}

func scaleServerTestStores(t *testing.T) map[string]*store.SQLiteStore {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	return map[string]*store.SQLiteStore{config.Driver: openScaleServerTestStore(t, config)}
}

func openScaleServerTestStore(t *testing.T, config store.DatabaseConfig) *store.SQLiteStore {
	t.Helper()
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

func newScalePeerServers(t *testing.T) peerServers {
	t.Helper()
	return newScalePeerServersCapturing(t, "")
}

// newScalePeerServersCapturing names who writes the change log (MySQL).
func newScalePeerServersCapturing(t *testing.T, capture string) peerServers {
	t.Helper()
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if capture != "" {
		setFixtureCapture(t, &config, capture)
	}
	redisServer := miniredis.RunT(t)
	prefix := fmt.Sprintf("scale-p03-%d", time.Now().UnixNano())
	uploads := t.TempDir()
	var peers peerServers
	if config.Driver == "sqlite" {
		peers.sqlitePath = config.Path
	}
	for index := range 2 {
		repo, err := store.OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redisServer.Addr()}, Prefix: prefix, ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = coordinator.Close() })
		repo.SetWorkspaceCoordinator(coordinator)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		service := &server{store: repo, uploadPath: uploads, coordinator: coordinator, coordinationContext: ctx}
		host := httptest.NewServer(newTestHandler(t, service))
		t.Cleanup(host.Close)
		peers.stores[index], peers.servers[index], peers.deafen[index] = repo, service, cancel
		if index == 0 {
			peers.first = host
		} else {
			peers.second = host
		}
	}
	return peers
}
