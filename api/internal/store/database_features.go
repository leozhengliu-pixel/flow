package store

import (
	"os"
	"strings"
)

func normalizeDatabaseDriver(driver string) string {
	switch driver = strings.ToLower(strings.TrimSpace(driver)); driver {
	case "":
		return "sqlite"
	case "postgresql":
		return "postgres"
	default:
		return driver
	}
}

func metadataFeatureSetting(setting, driver string) string {
	if value := strings.ToLower(strings.TrimSpace(os.Getenv(setting))); value != "" {
		return value
	}
	// All supported database drivers use the same defaults. Explicit
	// environment settings are handled above and still take precedence.
	switch normalizeDatabaseDriver(driver) {
	case "sqlite", "mysql", "postgres":
		return "on"
	default:
		return "off"
	}
}

func metadataFeatureEnabled(setting, driver string) bool {
	switch metadataFeatureSetting(setting, driver) {
	case "on", "1", "true":
		return true
	default:
		return false
	}
}

func (s *SQLiteStore) databaseDriver() string {
	if s == nil {
		return ""
	}
	return s.dialect
}
