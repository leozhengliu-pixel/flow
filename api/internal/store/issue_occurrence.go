package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"reflect"
	"time"

	"flow/api/internal/domain"
)

func issueOccurrencePlan(ctx context.Context) *PostCommitPlan {
	p, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
	if p != nil && (p.event == "issue.updated" || p.event == "issue.batch_updated") {
		return p
	}
	return nil
}

func freshOccurrence(n domain.Notification) domain.Notification {
	n.CreatedAt = n.UpdatedAt
	n.LatestActorIDs = []string{n.Actor.ID}
	n.OccurrenceCount = 1
	return n
}

// RecordIssueOccurrence records only an aggregation whose fresh alternative
// uses the same delivery keys, recipient, category and enqueue time.
func (p *PostCommitPlan) RecordIssueOccurrence(merged, fresh domain.Notification) {
	if p == nil || merged.ID != fresh.ID {
		return
	}
	key := contentRecordKey{merged.IssueID, merged.ID}
	if p.occurrences == nil {
		p.occurrences = make(map[contentRecordKey][32]byte)
	}
	_, multiple := p.occurrences[key]
	p.occurrences[key] = [32]byte{}
	// A read followed by a new occurrence starts without recipient settings.
	if multiple || merged.Favorite || merged.FavoritedAt != nil || merged.SnoozedUntil != nil || !reflect.DeepEqual(freshOccurrence(merged), fresh) {
		return
	}
	if _, hash, err := contentRecordHash(merged); err == nil {
		p.occurrences[key] = hash
	}
}

// SQL timestamp patches can reorder JSON keys. Compare all stored fields
// except these two dates, independently of the callback's display refresh.
func occurrenceFingerprint(raw []byte, read bool) [32]byte {
	var zero [32]byte
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return zero
	}
	fields := map[string]any{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return zero
		}
		if _, duplicate := fields[name]; duplicate {
			return zero
		}
		var value any
		if d.Decode(&value) != nil {
			return zero
		}
		fields[name] = value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return zero
	}
	if value, ok := fields["updatedAt"].(string); !ok {
		return zero
	} else if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
		return zero
	}
	if read {
		value, ok := fields["readAt"].(string)
		if !ok {
			return zero
		}
		if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
			return zero
		}
	} else if fields["readAt"] != nil {
		return zero
	}
	delete(fields, "readAt")
	delete(fields, "updatedAt")
	encoded, err := json.Marshal(fields)
	if err != nil {
		return zero
	}
	return sha256.Sum256(encoded)
}

func resolveIssueRead(ctx context.Context, key contentRecordKey, current []byte, n *domain.Notification) bool {
	p := issueOccurrencePlan(ctx)
	if p == nil || p.occurrences[key] == ([32]byte{}) || p.unread[key] == ([32]byte{}) {
		return false
	}
	if _, hash, err := contentRecordHash(*n); err != nil || hash != p.occurrences[key] || occurrenceFingerprint(current, true) != p.unread[key] {
		return false
	}
	*n = freshOccurrence(*n)
	return true
}
