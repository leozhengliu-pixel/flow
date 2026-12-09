package main

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func admissionScaleDatabaseConfig(t *testing.T) store.DatabaseConfig {
	t.Helper()
	driver, databaseURL := os.Getenv("FLOW_TEST_DATABASE_DRIVER"), os.Getenv("FLOW_TEST_DATABASE_URL")
	if driver == "" && databaseURL == "" {
		driver, databaseURL = os.Getenv("FLOW_MCP_TEST_DATABASE_DRIVER"), os.Getenv("FLOW_MCP_TEST_DATABASE_URL")
	}
	if driver == "" && databaseURL == "" {
		return store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "p07.db"), MaxOpenConns: 1}
	}
	if driver == "" || databaseURL == "" {
		t.Fatal("both test database driver and URL are required")
	}
	config := store.DatabaseConfig{Driver: driver, URL: databaseURL, MaxOpenConns: 4}
	if driver == "sqlite" {
		config.Path, config.MaxOpenConns = databaseURL, 1
	}
	return config
}

func admissionScaleFixture(t *testing.T) *mcpContractFixture {
	t.Helper()
	config := admissionScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.URL = config.Path
	}
	return scaleExternalFixture(t, config.Driver, config.URL)
}

func scaleWait(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !condition() {
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("admission did not reach the expected state")
		}
	}
}

func TestScaleExistingLimits(t *testing.T) {
	for _, name := range []string{"FLOW_METADATA_READ_CONCURRENCY", "FLOW_METADATA_READ_QUEUE_LIMIT", "FLOW_METADATA_READ_QUEUE_TIMEOUT", "FLOW_RESOURCE_READ_CONCURRENCY", "FLOW_RESOURCE_READ_QUEUE_LIMIT", "FLOW_RESOURCE_READ_QUEUE_TIMEOUT"} {
		t.Setenv(name, "")
	}
	metadata, projection := metadataReadGateFromEnv(false), projectionGateFromEnv()
	if cap(metadata.slots) != 4 || metadata.maxQueue != 64 || metadata.wait != 20*time.Second || cap(projection.slots) != 6 || projection.maxQueue != 128 || projection.wait != 15*time.Second {
		t.Fatal("existing admission limits changed")
	}
}

func TestMetadataMemoryReadConcurrency(t *testing.T) {
	t.Setenv("FLOW_METADATA_MEMORY_BYTES", "4294967296")
	t.Setenv("FLOW_METADATA_READ_CONCURRENCY", "")
	if defaultOff, defaultOn := cap(metadataReadGateFromEnv(false).slots), cap(metadataReadGateFromEnv(true).slots); defaultOff != 4 || defaultOn != 8 {
		t.Fatalf("read slots off/on = %d/%d", defaultOff, defaultOn)
	}
	t.Setenv("FLOW_METADATA_READ_CONCURRENCY", "6")
	if got := cap(metadataReadGateFromEnv(true).slots); got != 6 {
		t.Fatalf("read slots = %d, want the explicit override", got)
	}
}

func TestColdProjectionMemoryConcurrency(t *testing.T) {
	t.Setenv("FLOW_COLD_PROJECTION_CONCURRENCY", "")
	for _, test := range []struct {
		bytes string
		want  int
	}{
		{"536870912", 2},
		{"3221225472", 6},
		{"8589934592", 8},
	} {
		t.Setenv("FLOW_METADATA_MEMORY_BYTES", test.bytes)
		if got := cap((&server{}).coldGate().slots); got != test.want {
			t.Fatalf("%s-byte target: %d COLD projection slots, want %d", test.bytes, got, test.want)
		}
	}
	t.Setenv("FLOW_COLD_PROJECTION_CONCURRENCY", "3")
	if got := cap((&server{}).coldGate().slots); got != 3 {
		t.Fatalf("%d COLD projection slots, want the explicit override", got)
	}
}

func TestScaleRecordReadsBypassSaturatedProjectionGate(t *testing.T) {
	// Point reads and directory lists bypass the full projection gate.
	var cursorKey [32]byte
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(cursorKey[:]))
	f := admissionScaleFixture(t)
	workspace := f.data.Workspace.URLKey
	client := &http.Client{Transport: issueReadKeyTransport{secret: f.secret}, Timeout: 5 * time.Second}
	manifest := f.host.URL + "/api/sync/manifest?surface=projects-page"
	if got := authRequestStatus(t, client, http.MethodGet, manifest, nil, workspace); got != http.StatusOK {
		t.Fatalf("projects manifest before saturation: HTTP %d", got)
	}

	gate := f.service.projectionGate
	servedBefore, rejectedBefore := gate.served.Load(), gate.rejected.Load()
	gate.wait = time.Millisecond
	gate.maxQueue = 0
	for range cap(gate.slots) {
		gate.slots <- struct{}{}
	}
	defer func() {
		for range cap(gate.slots) {
			<-gate.slots
		}
	}()
	for _, read := range []struct{ name, path string }{
		{"project detail", "/api/projects/" + f.data.Projects[0].ID},
		{"initiative detail", "/api/initiatives/" + f.data.Initiatives[0].ID},
		{"project list", "/api/projects?limit=1"},
		{"issue template list", "/api/issue-templates"},
	} {
		if got := authRequestStatus(t, client, http.MethodGet, f.host.URL+read.path, nil, f.data.Workspace.URLKey); got != http.StatusOK {
			t.Fatalf("%s status = %d, want %d", read.name, got, http.StatusOK)
		}
	}
	if gate.served.Load() != servedBefore || gate.rejected.Load() != rejectedBefore {
		t.Fatal("narrow reads entered the full projection gate")
	}

	if got := authRequestStatus(t, client, http.MethodGet, manifest, nil, workspace); got != http.StatusServiceUnavailable {
		t.Fatalf("projects manifest under saturation: HTTP %d, want %d", got, http.StatusServiceUnavailable)
	}
	if served, rejected := gate.served.Load()-servedBefore, gate.rejected.Load()-rejectedBefore; served != 0 || rejected != 1 {
		t.Fatalf("projection gate served %d and rejected %d, want 0 served and 1 rejected", served, rejected)
	}
}

func TestScaleExistingGateCancellation(t *testing.T) {
	for _, projection := range []bool{false, true} {
		name := "bootstrap"
		if projection {
			name = "projection"
		}
		t.Run(name, func(t *testing.T) {
			gate := newMetadataReadGate(1, 4, time.Second, 0)
			var calls atomic.Int64
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
			var handler http.Handler = gate.wrap(next)
			if projection {
				handler = gate.holdProjections(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if acquireProjection(r) {
						next.ServeHTTP(w, r)
					}
				}))
			}
			gate.slots <- struct{}{}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/projects/p07", nil).WithContext(ctx))
			}()
			scaleWait(t, func() bool { return gate.queued.Load() == 1 })
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled waiter did not exit")
			}
			if calls.Load() != 0 || gate.queued.Load() != 0 || gate.cancelled.Load() != 1 || len(gate.slots) != 1 {
				t.Fatal("cancelled waiter retained work")
			}
			<-gate.slots
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/projects/p07", nil))
			if calls.Load() != 1 || len(gate.slots) != 0 {
				t.Fatal("next request did not release its slot")
			}
		})
	}
}

func TestScaleExistingGatePanicAndNesting(t *testing.T) {
	for _, projection := range []bool{false, true} {
		gate := newMetadataReadGate(1, 4, time.Second, 0)
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if projection && (!acquireProjection(r) || !acquireProjectionWaiting(r)) {
				t.Fatal("nested projection did not reuse its slot")
			}
			panic(http.ErrAbortHandler)
		})
		var handler http.Handler = gate.wrap(next)
		if projection {
			handler = gate.holdProjections(next)
		}
		for range 3 {
			func() {
				defer func() {
					if recover() != http.ErrAbortHandler {
						t.Fatal("unexpected panic")
					}
				}()
				handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/projects/p07", nil))
			}()
			if len(gate.slots) != 0 || gate.queued.Load() != 0 {
				t.Fatal("panic leaked an admission slot")
			}
		}
	}
}

func TestScaleExistingMCPLimiterCancellationAndNesting(t *testing.T) {
	limiter := newToolCallLimiter(1)
	ctx, release, err := limiter.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, nestedRelease, err := limiter.acquire(ctx)
	if err != nil || len(limiter.slots) != 1 {
		t.Fatal("nested MCP call reserved a second slot")
	}
	nestedRelease()
	waiter, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = limiter.acquire(waiter)
	if !errors.Is(err, context.Canceled) || len(limiter.slots) != 1 {
		t.Fatal("cancelled MCP waiter retained a slot")
	}
	release()
	if len(limiter.slots) != 0 {
		t.Fatal("MCP caller retained a slot")
	}
}

func TestScalePermissionMatrixAdmission(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	checkScalePermissionMatrix(t, admissionScaleDatabaseConfig(t))
}

func TestScaleFixturePreservesUnrelatedAccount(t *testing.T) {
	config := admissionScaleDatabaseConfig(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	const password = "p07-unrelated-password"
	user, token, err := repo.Register(t.Context(), "Unrelated P07 account", idgen.New("p07-unrelated-")+"@example.test", password)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.VerifyEmail(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	data, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), user), "Unrelated P07 workspace", idgen.New("p07-unrelated-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = repo.DeleteWorkspace(context.Background(), data.Workspace.URLKey)
		_ = repo.EraseAccount(context.Background(), user.ID)
	})
	var owned domain.Bootstrap
	t.Run("owned-fixture", func(t *testing.T) {
		url := config.URL
		if config.Driver == "sqlite" {
			url = config.Path
		}
		f := scaleExternalFixture(t, config.Driver, url)
		owned = f.data
		if owned.Viewer.ID == user.ID || owned.Workspace.URLKey == data.Workspace.URLKey {
			t.Fatal("fixture reused an unrelated principal")
		}
		client := &http.Client{Transport: issueReadKeyTransport{secret: f.secret}}
		authRequest[domain.Project](t, client, "GET", f.host.URL+"/api/projects/"+f.data.Projects[0].ID, nil, f.data.Workspace.URLKey, http.StatusOK)
	})
	if _, _, err = repo.Login(t.Context(), owned.Viewer.Email, databaseScaleFixturePassword); err == nil {
		t.Fatal("owned fixture account survived cleanup")
	}
	if session, _, err := repo.Login(t.Context(), user.Email, password); err != nil || session.User.ID != user.ID {
		t.Fatal("fixture changed unrelated credentials")
	}
	if err = repo.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if repo.HasWorkspace(owned.Workspace.URLKey) || !repo.HasWorkspace(data.Workspace.URLKey) {
		t.Fatal("fixture cleanup changed the wrong workspace")
	}
}
