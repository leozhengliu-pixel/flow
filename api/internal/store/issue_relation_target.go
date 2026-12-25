package store

import "unicode/utf8"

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
