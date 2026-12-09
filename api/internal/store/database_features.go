package store

import (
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

func (s *SQLiteStore) databaseDriver() string {
	if s == nil {
		return ""
	}
	return s.dialect
}
