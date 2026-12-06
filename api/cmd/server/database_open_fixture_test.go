package main

import (
	"context"

	"flow/api/internal/store"
)

func openServingSQLiteFixture(ctx context.Context, path string) (*store.SQLiteStore, error) {
	return store.OpenDatabaseContext(ctx, sqliteFixtureConfig(path))
}

func sqliteFixtureConfig(path string) store.DatabaseConfig {
	return store.DatabaseConfig{Driver: "sqlite", Path: path, FixtureProfile: "test", FixturePassword: "test-password", MaxOpenConns: 1}
}
