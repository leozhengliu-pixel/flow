package store

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A canonical issue update with these three deltas is the identity for
// projectChangeProof.accept. It cannot witness an authority change. Only
// the transaction ID survives in the caller's duplicate check. Charge the
// original byte and scratch costs, but no decoded arrays or element maps.
// Unrecognized encodings still use the full decoder and its full charge.
func consumeIssueJournalTriple(b *metadataHydrationBudget, raw []byte, id, epoch string) bool {
	work := journalChangeBaseWork + 8*len(raw)
	if len(raw) > 1024 || len(raw) > b.bytes || work > b.work || !utf8.Valid(raw) || !json.Valid(raw) {
		return false
	}
	s := string(raw)
	take := func(literal string) bool {
		var ok bool
		s, ok = strings.CutPrefix(s, literal)
		return ok
	}
	// JSON validity was checked separately. QuotedPrefix locates the
	// end of a string even with nested quotes in a content record key.
	quoted := func() string {
		if len(s) < 2 || s[0] != '"' {
			return ""
		}
		token, err := strconv.QuotedPrefix(s)
		if err != nil {
			return ""
		}
		s = s[len(token):]
		return token[1 : len(token)-1]
	}
	if id == "" || epoch == "" || strings.Contains(id, "\\") || strings.Contains(epoch, "\\") ||
		!take(`{"txId":`) || quoted() != id || !take(`,"seq":"","authzEpoch":`) || quoted() != epoch || !take(`,"records":[`) {
		return false
	}
	for i, kind := range [...]string{"activities", "issue_field_history", "issues"} {
		if i != 0 && !take(",") {
			return false
		}
		if !take(`{"key":{"Kind":`) || quoted() != kind || !take(`,"ID":`) || quoted() == "" || !take(`},"version":`) {
			return false
		}
		version, err := strconv.ParseInt(quoted(), 10, 64)
		if err != nil || version <= 0 || !take(`,"deleted":false}`) {
			return false
		}
	}
	if s != `],"invalidations":[]}` && s != `],"eventOnly":false,"invalidations":[]}` {
		return false
	}
	b.bytes -= len(raw)
	b.work -= work
	return true
}
