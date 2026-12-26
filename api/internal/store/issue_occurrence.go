package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

const issueOccurrenceWindow = 6 * time.Hour

// CanAggregateNotification applies the same unread window to a callback
// snapshot and to a group read under its row lock.
func CanAggregateNotification(item *domain.Notification, groupKey string, now time.Time) bool {
	return item.GroupKey == groupKey && item.ReadAt == nil && item.DeletedAt == nil && item.ArchivedAt == nil && now.Sub(item.UpdatedAt) <= issueOccurrenceWindow
}

// IssueNotificationGroup selects the oldest eligible unread entry, even
// when a later entry is snoozed or an older one was marked unread again.
// Track ambiguity separately for the single-group read reconciliation.
type IssueNotificationGroup struct {
	Selected *domain.Notification
	Multiple bool
}

func (g *IssueNotificationGroup) Consider(item, next *domain.Notification) {
	if item.IssueID != next.IssueID || item.RecipientID != next.RecipientID || !CanAggregateNotification(item, next.GroupKey, next.CreatedAt) {
		return
	}
	if current := g.Selected; current != nil {
		g.Multiple = true
		if item.CreatedAt.After(current.CreatedAt) || item.CreatedAt.Equal(current.CreatedAt) && item.ID >= current.ID {
			return
		}
	}
	g.Selected = item
}

// MergeIssueOccurrence keeps the group's identity and recipient settings.
func MergeIssueOccurrence(group *domain.Notification, next domain.Notification) {
	group.OccurrenceCount += next.OccurrenceCount
	group.Actor = next.Actor
	for _, actor := range next.LatestActorIDs {
		if !slices.Contains(group.LatestActorIDs, actor) {
			group.LatestActorIDs = append(group.LatestActorIDs, actor)
		}
	}
	if len(group.LatestActorIDs) > 3 {
		group.LatestActorIDs = group.LatestActorIDs[len(group.LatestActorIDs)-3:]
	}
	group.SourceType, group.SourceID, group.CommentID = next.SourceType, next.SourceID, next.CommentID
	group.ActivityID, group.UpdatedAt = next.ActivityID, next.UpdatedAt
}

// RequeueIssueDelivery keeps the channel's history. Each new email starts
// with its full allowance of attempts.
func RequeueIssueDelivery(d *domain.NotificationDelivery, status string, now time.Time) {
	if d.Channel == "chat" && status == "pending" || d.Channel == "email" && (status == "pending" || status == "digest") {
		d.NextAttemptAt = nil
		if d.Channel == "email" {
			d.Attempts = 0
		}
	}
	d.Status, d.UpdatedAt = status, now
}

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

type inboxRead struct {
	fields [32]byte
	read   bool
}

// SQL timestamp patches can reorder JSON keys. Compare all stored fields
// except these two dates, independently of the callback's display refresh.
func occurrenceFingerprint(raw []byte) (hash [32]byte, readAt *time.Time, updatedAt time.Time) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return
	}
	fields := map[string]any{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return
		}
		if _, duplicate := fields[name]; duplicate {
			return
		}
		var value any
		if d.Decode(&value) != nil {
			return
		}
		fields[name] = value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || len(bytes.TrimSpace(raw[d.InputOffset():])) != 0 {
		return
	}
	value, _ := fields["updatedAt"].(string)
	updatedAt, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return
	}
	if fields["readAt"] != nil {
		value, _ := fields["readAt"].(string)
		at, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return
		}
		readAt = &at
	}
	delete(fields, "readAt")
	delete(fields, "updatedAt")
	encoded, err := json.Marshal(fields)
	if err != nil {
		return
	}
	return sha256.Sum256(encoded), readAt, updatedAt
}

func resolveIssueRead(ctx context.Context, key contentRecordKey, before inboxRead, current []byte, n *domain.Notification) bool {
	fields, readAt, updatedAt := occurrenceFingerprint(current)
	if readAt == nil || fields == ([32]byte{}) || fields != before.fields {
		return false
	}
	if before.read {
		// A repeated read belongs to the old occurrence. Keep its timestamps
		// when editing that row, and leave a fresh unread occurrence alone.
		if n.ReadAt != nil {
			n.ReadAt, n.UpdatedAt = readAt, updatedAt
		}
		return true
	}
	p := issueOccurrencePlan(ctx)
	if p == nil || p.occurrences[key] == ([32]byte{}) {
		return false
	}
	if _, hash, err := contentRecordHash(*n); err != nil || hash != p.occurrences[key] {
		return false
	}
	*n = freshOccurrence(*n)
	return true
}
