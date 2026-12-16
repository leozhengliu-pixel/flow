//go:build loadtest

package main

import (
	"reflect"
	"testing"

	appconfig "flow/api/internal/config"
)

// The seed must write what a server writes. Settings that decide stored
// rows (the search index cap above all) recorded different search index
// rules in the seed, so every replica start rewrote every metadata search
// document of the run database.
func TestLoadRigSeedUsesServerDatabaseSettings(t *testing.T) {
	t.Setenv("FLOW_DATABASE_DRIVER", "postgres")
	t.Setenv("FLOW_DATABASE_URL", "postgres://flow:flow@127.0.0.1:1/flow_seed?sslmode=disable")
	t.Setenv("FLOW_DATABASE_PATH", "")
	server, err := appconfig.Load()
	if err != nil {
		t.Fatal(err)
	}
	seed := loadRigDatabaseConfig(t)
	if seed.SearchIndexMaxChars != server.Database.SearchIndexMaxChars || seed.SearchIndexMaxChars == 0 {
		t.Fatalf("seed search index cap %d, server %d", seed.SearchIndexMaxChars, server.Database.SearchIndexMaxChars)
	}
	want := server.Database
	want.Path = ""
	want.FixtureProfile, want.FixturePassword = "test", "test-password"
	want.MaxOpenConns, want.MaxIdleConns = 8, 8
	if !reflect.DeepEqual(seed, want) {
		t.Fatalf("seed database settings differ from the server's\n seed %+v\nserver %+v", seed, want)
	}
}
