package store

import (
	"os"
	"testing"
)

func TestMetadataFeatureDefaultsByDatabaseDriver(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "")
	// In-process callers can select a driver independent of the environment.
	t.Setenv("FLOW_DATABASE_DRIVER", "sqlite")
	for _, tc := range []struct {
		name, driver string
		defaultOn    bool
	}{
		{"implicit SQLite", "", true},
		{"SQLite", "sqlite", true},
		{"MySQL", "mysql", true},
		{"PostgreSQL", "postgres", true},
		{"PostgreSQL alias", " PostgreSQL ", true},
		{"unsupported driver", "unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []string{"unset", "", "on", "off"} {
				for _, flag := range []string{"FLOW_BOUNDED_METADATA", "FLOW_RECORD_HYDRATION", "FLOW_RECORD_JOURNAL"} {
					t.Setenv(flag, mode)
					if mode == "unset" {
						if err := os.Unsetenv(flag); err != nil {
							t.Fatal(err)
						}
					}
				}
				want := mode == "on" || (mode == "" || mode == "unset") && tc.defaultOn
				repo := &SQLiteStore{dialect: normalizeDatabaseDriver(tc.driver)}
				ctx := repo.ContextWithDatabaseFeatures(t.Context())
				bounded := boundedMetadataRequested(tc.driver)
				for flag, got := range map[string]bool{
					"FLOW_BOUNDED_METADATA": bounded,
					"FLOW_RECORD_HYDRATION": RecordHydrationEnabled(ctx),
					"FLOW_RECORD_JOURNAL":   repo.RecordJournalEnabled(),
				} {
					if got != want {
						t.Errorf("%s with setting %q = %t, want %t", flag, mode, got, want)
					}
				}
			}
		})
	}
}

func TestImplicitBoundedMetadataRespectsDisabledDependencies(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_RECORD_PEER_SYNC", "")
	if !boundedMetadataRequested("sqlite") {
		t.Fatal("enabling dependencies alone did not enable bounded metadata on SQLite")
	}
	for flag, mode := range map[string]string{
		"FLOW_RECORD_HYDRATION": "off",
		"FLOW_RECORD_JOURNAL":   "off",
	} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv(flag, mode)
			if boundedMetadataRequested("mysql") || boundedMetadataRequested("postgres") {
				t.Fatal("implicit bounded metadata ignored an explicit dependency setting")
			}
		})
	}
}
