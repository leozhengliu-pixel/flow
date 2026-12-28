package store

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func groupActivityFixture(t *testing.T) (scaleFixture, *SQLiteStore) {
	t.Helper()
	f := journalScaleDatabase(t)
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	return f, view
}

func TestIssueActivityGroupDifferential(t *testing.T) {
	f, view := groupActivityFixture(t)
	ws := f.data.Workspace.URLKey
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ctx := context.WithValue(t.Context(), legacyContentWriteBudgetKey{}, view)
	for _, test := range []struct {
		name string
		n    int
	}{
		{"one", 1}, {"ten", 10}, {"hundred", 100}, {"lastSingle", 201}, {"heads", 10}, {"merged", 10}, {"mixed", 10}, {"repeat", 10}, {"budget", 10}, {"packet", 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			items := map[string][]domain.ActivityEvent{}
			for i := range test.n {
				id := fmt.Sprintf("item-%03d", i)
				event := domain.ActivityEvent{ID: "created-" + id, Actor: f.data.Viewer, Type: "issue.created", CreatedAt: at}
				if test.name == "mixed" && i == 2 {
					event.Metadata = domain.ActivityMetadata{"initialCycle": "new"}
				}
				items[id] = []domain.ActivityEvent{event}
			}
			heads := map[string]domain.ActivityEvent{}
			if test.name == "heads" || test.name == "merged" {
				for id, rows := range items {
					head := rows[0]
					head.ID = "prior-" + id
					head.Type = "issue.updated"
					head.CreatedAt = at.Add(-2 * time.Hour)
					head.Metadata = domain.ActivityMetadata{"priority": "2"}
					heads[id] = head
					rows[0].Type = "issue.updated"
					rows[0].Metadata = domain.ActivityMetadata{"state": "Done"}
					items[id] = append([]domain.ActivityEvent{head}, rows...)
				}
				if test.name == "merged" {
					merged := heads["item-001"]
					merged.Metadata = domain.ActivityMetadata{"priority": "2", "state": "Done"}
					merged.UpdatedAt = &at
					items["item-001"] = []domain.ActivityEvent{merged}
					delete(items, "item-002")
				}
			}
			if test.name == "repeat" {
				edit := items["item-000"][0]
				edit.Metadata = domain.ActivityMetadata{"cycle": "next"}
				items["item-000"] = append(items["item-000"], edit)
			}
			if test.name == "budget" {
				release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting() - (1 << 20))
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			run := func(group bool) (issueBatchSnapshot, int) {
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if test.name == "packet" {
					tx.importPacket = 256 << 10
				}
				if test.name == "mixed" {
					for _, id := range []string{"item-004", "item-006"} {
						prior := items[id][0]
						if id == "item-004" {
							prior.Metadata = domain.ActivityMetadata{"cycle": "old"}
						}
						if err := writeContentRecord(ctx, tx, ws, "activity", id, prior); err != nil {
							t.Fatal(err)
						}
					}
				}
				remaining := maps.Clone(heads)
				for _, id := range sortedKeys(heads) {
					if err := writeContentRecord(ctx, tx, ws, "activity", id, heads[id]); err != nil {
						t.Fatal(err)
					}
				}
				used := view.MetadataWorkUsedForTesting()
				inserts := 0
				writeCtx := ctx
				if len(heads) > 0 {
					writeCtx = withIssueRecordWriteAdmission(t.Context(), view)
				}
				observed := WithSQLStatementObserver(writeCtx, func(q string) {
					if strings.HasPrefix(q, contentRecordUpsertPrefix) {
						inserts++
					}
				})
				if group {
					if err := writeIssueActivities(observed, tx, ws, items, remaining); err != nil {
						t.Fatal(err)
					}
				} else {
					for _, id := range sortedKeys(items) {
						for _, item := range items[id] {
							if head, exists := remaining[id]; exists && head.ID == item.ID {
								delete(remaining, id)
								if reflect.DeepEqual(head, item) {
									continue
								}
							}
							if err := writeContentRecord(observed, tx, ws, "activity", id, item); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				if group && test.name == "heads" && inserts != 1 {
					t.Fatalf("appends with prior heads used %d upserts", inserts)
				}
				for id, head := range remaining {
					if err := deleteIssueActivity(ctx, tx, ws, id, head.ID); err != nil {
						t.Fatal(err)
					}
				}
				if view.MetadataWorkUsedForTesting() != used {
					t.Fatal("activity work retained")
				}
				if group && (test.name == "budget" || test.name == "packet" && tx.dialect == "mysql" || test.name == "repeat") && inserts != test.n+len(items["item-000"])-1 {
					t.Fatalf("single-row fallback wrote %d statements", inserts)
				}
				bill := tx.writtenBytes
				event := domainEventRow{ID: "evt_" + ws, WorkspaceKey: ws, WorkspaceID: f.data.Workspace.ID, Type: "issue.created", AggregateID: "item-000", CreatedAt: at.Format(time.RFC3339Nano), Payload: []byte(`{"id":"item-000"}`)}
				return issueContentSnapshot(t, ctx, f, tx, event), bill
			}
			want, cost := run(false)
			got, bill := run(true)
			if !reflect.DeepEqual(got, want) || cost != bill {
				t.Fatalf("rows equal=%t journal equal=%t bytes=%d want %d", reflect.DeepEqual(got.content, want.content), reflect.DeepEqual(got.change, want.change), bill, cost)
			}
		})
	}
}

// The ID is absent at the probe. Preserve the normal upsert and cycle cleanup
// if the row appears before the grouped statement executes.
func TestIssueActivityGroupPeerWrite(t *testing.T) {
	f, view := groupActivityFixture(t)
	ws := f.data.Workspace.URLKey
	ctx := context.WithValue(t.Context(), legacyContentWriteBudgetKey{}, view)
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	at := time.Now().UTC()
	items := map[string][]domain.ActivityEvent{}
	for _, id := range []string{"first", "second"} {
		items[id] = []domain.ActivityEvent{{ID: "created-" + id, Type: "issue.created", Actor: f.data.Viewer, CreatedAt: at}}
	}
	inserted := false
	observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if inserted || !strings.HasPrefix(q, contentRecordUpsertPrefix) || len(args) != 20 {
			return
		}
		inserted = true
		peer := tx
		// SQLite serializes writers. Inject the same row on this connection.
		if tx.dialect != "sqlite" {
			peer, err = f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Rollback()
		}
		other := items["first"][0]
		other.Metadata = domain.ActivityMetadata{"cycle": "peer"}
		other.CreatedAt = at.Add(time.Hour)
		if err := writeContentRecord(ctx, peer, ws, "activity", "first", other); err != nil {
			t.Fatal(err)
		}
		if peer != tx {
			if err := peer.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err := writeIssueActivities(observed, tx, ws, items, nil); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	var last string
	if err := tx.QueryRowContext(ctx, `SELECT c.data,a.last_at FROM workspace_content_records c JOIN issue_actor_records a ON a.workspace_key=c.workspace_key AND a.issue_id=c.resource_id AND a.user_id=c.owner_id WHERE c.workspace_key=? AND c.kind='activity' AND c.resource_id='first' AND c.id='created-first'`, ws).Scan(&raw, &last); err != nil {
		t.Fatal(err)
	}
	var stored domain.ActivityEvent
	if !inserted || json.Unmarshal(raw, &stored) != nil || !stored.CreatedAt.Equal(at) || len(stored.Metadata) != 0 || last != at.Add(time.Hour).Format(issueRecordTimestamp) ||
		len(noticeResultRows(t, tx, ws, "SELECT cycle_id FROM issue_activity_cycles WHERE workspace_key=? AND activity_id='created-first'")) != 0 {
		t.Fatalf("peer inserted=%t, activity time=%v, actor time=%s", inserted, stored.CreatedAt, last)
	}
}
