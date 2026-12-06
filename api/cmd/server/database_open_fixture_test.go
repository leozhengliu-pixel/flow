package main

import (
	"context"
	"net/http/httptest"
	"testing"

	"flow/api/internal/store"
)

func openServingSQLiteFixture(ctx context.Context, path string) (*store.SQLiteStore, error) {
	return store.OpenDatabaseContext(ctx, sqliteFixtureConfig(path))
}

func sqliteFixtureConfig(path string) store.DatabaseConfig {
	return store.DatabaseConfig{Driver: "sqlite", Path: path, FixtureProfile: "test", FixturePassword: "test-password", MaxOpenConns: 1}
}

func openSQLiteFixtureHost(t *testing.T, path string) (*store.SQLiteStore, *httptest.Server) {
	t.Helper()
	repo, err := openServingSQLiteFixture(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	host := httptest.NewServer(newTestHandler(t, &server{store: repo, uploadPath: t.TempDir()}))
	t.Cleanup(host.Close)
	return repo, host
}
