package store

import (
	"slices"
	"strings"
)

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

// nonDocumentWriteTables lists tables whose INSERT/UPDATE/DELETE statements,
// including all schema triggers and foreign-key cascades, can never add a
// field='documents' entry to record_journal_dirty or record_journal_context.
// Any table not listed here (or any workspace_metadata_records /
// workspace_content_records write not proven disjoint from 'documents') is
// treated conservatively as possibly dirtying documents.
var nonDocumentWriteTables = map[string]bool{
	"account_state":                   true,
	"agent_run_keys":                  true,
	"application_agent_activities":    true,
	"application_agent_tasks":         true,
	"application_installations":       true,
	"audit_chain_heads":               true,
	"audit_events":                    true,
	"auth_account_state":              true,
	"auth_email_events":               true,
	"auth_identities":                 true,
	"auth_session_security":           true,
	"auth_sessions":                   true,
	"auth_tokens":                     true,
	"auth_users":                      true,
	"customer_filter_records":         true,
	"customer_request_filter_records": true,
	"domain_event_sequencing":         true,
	"domain_events":                   true,
	"file_uploads":                    true,
	"issue_activity_cycles":           true,
	"issue_actor_records":             true,
	"issue_attachment_records":        true,
	"issue_attribute_records":         true,
	"issue_collection_counts":         true,
	"issue_count_revisions":           true,
	"issue_identifier_aliases":        true,
	"issue_label_records":             true,
	"issue_label_tombstones":          true,
	"issue_number_sequences":          true,
	"issue_permission_records":        true,
	"issue_records":                   true,
	"issue_scope_counts":              true,
	"issue_search_documents":          true,
	"issue_search_fts":                true,
	"issue_subscriber_records":        true,
	"metadata_catalog":                true,
	"metadata_catalog_collections":    true,
	"metadata_catalog_relations":      true,
	"metadata_field_versions":         true,
	"metadata_search_documents":       true,
	"metadata_search_fts":             true,
	"post_commit_jobs":                true,
	"project_progress_coverage":       true,
	"project_split_state":             true,
	"recently_viewed":                 true,
	"record_journal":                  true,
	"record_journal_active":           true,
	"record_journal_coverage":         true,
	"record_journal_event_pending":    true,
	"record_journal_events":           true,
	"record_journal_mode":             true,
	"record_versions":                 true,
	"release_issue_filter_records":    true,
	"search_history":                  true,
	"team_memberships":                true,
	"webhook_deliveries":              true,
	"workspace_authz_epochs":          true,
	"workspace_cache_revisions":       true,
	"workspace_departures":            true,
	"workspace_event_seq":             true,
	"workspace_invitations":           true,
	"workspace_memberships":           true,
	"workspace_record_journal_heads":  true,
	"workspace_states":                true,
}

// Accept only single-target statements. In particular a multi-table UPDATE
// can assign a different table from the first one named in the query.
func ordinaryWriteTarget(q string) string {
	if strings.ContainsAny(q, ";#") || strings.Contains(q, "/*") || strings.Contains(q, "--") {
		return ""
	}
	for _, prefix := range []string{"INSERT INTO ", "INSERT IGNORE INTO ", "UPDATE ", "DELETE FROM "} {
		if rest, ok := strings.CutPrefix(q, prefix); ok {
			i := strings.IndexAny(rest, " (\t\r\n")
			if i < 1 {
				return ""
			}
			if prefix == "UPDATE " && !strings.HasPrefix(strings.TrimSpace(rest[i:]), "SET ") {
				return ""
			}
			return rest[:i]
		}
	}
	return ""
}

func statementMayDirtyDocuments(query string, args []any) bool {
	q := strings.TrimSpace(query)
	if q == "SET @flow_record_tx=''" {
		return false
	}
	table := ordinaryWriteTarget(q)
	if nonDocumentWriteTables[table] {
		return false
	}
	column, suffix := "field", " AND record_key=?"
	switch table {
	case "workspace_content_records":
		column, suffix = "kind", " AND resource_id=? AND id=?"
	case "workspace_metadata_records":
	default:
		return true
	}
	safe := func(value any) bool {
		v, ok := value.(string)
		if !ok {
			return false
		}
		if column == "field" {
			return v == "projects" || v == "users"
		}
		switch v {
		case "comment", "activity", "notification", "delivery", issueFieldHistoryKind:
			return true
		}
		return false
	}
	st := parseCaptureStatement(q, args)
	if st.unknown != "" || st.table != table {
		return true
	}
	for name := range st.assigned {
		if name == column || !captureIdentifier.MatchString(name) {
			return true
		}
	}
	if st.verb == captureInsert {
		i := slices.Index(st.columns, column)
		if i < 0 || len(st.tuples) == 0 {
			return true
		}
		for _, tuple := range st.tuples {
			if !tuple[i].known || !safe(tuple[i].value) {
				return true
			}
		}
		return false
	}
	if st.from != table || st.tail != "" {
		return true
	}
	v, ok := strings.CutPrefix(st.where, "workspace_key=? AND "+column+"=")
	if !ok {
		return true
	}
	v, ok = strings.CutSuffix(v, suffix)
	if !ok {
		return true
	}
	if v == "?" {
		return len(st.filterArgs) < 2 || !safe(st.filterArgs[1])
	}
	return len(v) < 3 || v[0] != '\'' || v[len(v)-1] != '\'' || !safe(v[1:len(v)-1])
}

func statementMayAddJournalDirty(query string) bool {
	q := strings.TrimSpace(query)
	single := !strings.ContainsAny(q, ";#") && !strings.Contains(q, "/*") && !strings.Contains(q, "--")
	if single && strings.HasPrefix(q, "DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE ") {
		return false
	}
	switch ordinaryWriteTarget(q) {
	case "metadata_catalog", "metadata_catalog_collections", "metadata_catalog_relations", "metadata_search_documents", "metadata_search_fts":
		return false
	case "record_journal_dirty":
		return !strings.HasPrefix(q, "DELETE FROM ")
	}
	return true
}
