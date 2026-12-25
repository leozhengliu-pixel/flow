package store

import "strings"

func plainReadStatement(query string) bool {
	return len(query) > 6 && strings.EqualFold(query[:6], "SELECT") && strings.ContainsAny(query[6:7], " \t\n\r")
}

// Only ordinary DML in this package can leave both locks intact. In
// particular a rollback to a savepoint may release a lock.
func statementTouchesAuthSession(query string) bool {
	q := strings.TrimSpace(query)
	if q == "SET @flow_record_tx=''" {
		return false
	}
	if !strings.HasPrefix(q, "UPDATE ") && !strings.HasPrefix(q, "DELETE ") && !strings.HasPrefix(q, "INSERT ") {
		return true
	}
	q = strings.ToLower(q)
	return strings.Contains(q, "auth_sessions") || strings.Contains(q, "auth_users") || strings.Contains(q, ";") || strings.Contains(q, "/*") || strings.Contains(q, "--")
}
