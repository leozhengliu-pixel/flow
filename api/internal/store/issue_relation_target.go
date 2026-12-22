package store

import (
	"context"
	"unicode/utf8"
)

// Keep the internal field outside the public "relation:" filter namespace.
// The digest preserves case distinctions on databases with folding collations
// and bounds the key even for imported relations with arbitrary target IDs.
func issueRelationTargetField(id string) string {
	// Match issueRecordDetail. JSON replaces each invalid byte separately
	// before StripJSONNUL removes NUL, which can otherwise join broken runes.
	if !utf8.ValidString(id) {
		id = string([]rune(id))
	}
	id = StripNUL(id)
	if id == "" {
		return ""
	}
	return "relationTarget:" + metadataFingerprint([]byte(id))
}

// hasIndexedIssueRelationTarget reports a candidate, including archived or
// hidden sources. A miss cannot authorize deletion. Version 7 does not prove
// historical coverage, and this lookup does not serialize concurrent writers.
func hasIndexedIssueRelationTarget(ctx context.Context, tx *sqlTx, workspace, id string) (bool, error) {
	field := issueRelationTargetField(id)
	if field == "" {
		return false, ErrIssueQuery
	}
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_attribute_records WHERE workspace_key=? AND field=? AND value='true')`, workspace, field).Scan(&found)
	return found, err
}
