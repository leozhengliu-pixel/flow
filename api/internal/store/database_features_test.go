package store

import (
	"os"
	"testing"
)

func TestBoundedMetadataDefaultsByDatabaseDriver(t *testing.T) {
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
				t.Setenv("FLOW_BOUNDED_METADATA", mode)
				if mode == "unset" {
					if err := os.Unsetenv("FLOW_BOUNDED_METADATA"); err != nil {
						t.Fatal(err)
					}
				}
				want := mode == "on" || (mode == "" || mode == "unset") && tc.defaultOn
				if got := boundedMetadataRequested(tc.driver); got != want {
					t.Errorf("bounded startup with setting %q = %t, want %t", mode, got, want)
				}
			}
		})
	}
}
