package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Exercise both the ordinary writer and SQLite's fused journal flush. The
// planned deltas can only drive a canonical reread, never a search response.
func TestSearchJournalPageCanonical(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	before, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	const key = "search-journal-project"
	putSearchFixture(t, f, "projects", key, domain.Project{ID: key, Name: "First"})
	epoch, err := f.AuthzEpoch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?`, id, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if revoked, err := f.AuthzEpoch(ctx, id); err != nil || revoked == epoch {
		t.Fatalf("role change did not advance the epoch: %v", err)
	}
	putSearchFixture(t, f, "projects", key, domain.Project{ID: key, Name: "Second"})
	version, deleted, err := f.RecordVersion(ctx, workspace, RecordKey{"projects", key})
	if err != nil || deleted {
		t.Fatal(version, deleted, err)
	}
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	gen, err := residentJournalGeneration(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	cursor := searchJournalCursor{workspace, id, gen, before}
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	page, err := readSearchJournalPage(ctx, tx, owner, cursor)
	want := RecordDelta{Key: RecordKey{"projects", key}, Version: version}
	if err != nil || page.next != before+3 || page.next != page.head || page.pending || !slices.Equal(page.records, []RecordDelta{want}) {
		t.Fatalf("committed edits: %+v, %v", page, err)
	}
	cursor.after = page.next
	page, err = readSearchJournalPage(ctx, tx, owner, cursor)
	if err != nil || page.next != cursor.after || page.head != cursor.after || page.pending || len(page.records) != 0 {
		t.Fatalf("replay after checkpoint: %+v, %v", page, err)
	}
}

// Each malformed stream lives in a rolled-back transaction. Keep the
// workspace's own journal prefix intact, including on shared test databases.
func TestSearchJournalPage(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	putSearchFixture(t, f, "projects", "baseline", domain.Project{ID: "baseline", Name: "Baseline"})
	base, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
	if err != nil || base <= 0 {
		t.Fatal(base, err)
	}
	ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	for _, mode := range []string{
		"batch", "batch-resume", "coalesce", "authz", "pending", "pending-only", "stranded", "uncovered", "pending-event", "generation", "wrong-key",
		"pruned", "at-floor", "ahead", "first", "middle", "tail", "duplicate", "boundary-duplicate",
		"oversize", "workspace", "issues", "unknown", "old-epoch", "bad-id", "bad-version", "cancelled", "bounded", "work-limit",
	} {
		t.Run(mode, func(t *testing.T) {
			tx, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			gen, err := residentJournalGeneration(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			cursor := searchJournalCursor{ws, id, gen, base}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			head := base
			insert := func(offset int64, change CommittedChange) string {
				t.Helper()
				txID := idgen.New("rj")
				if change.TxID == "" {
					change.TxID = txID
				}
				if change.AuthzEpoch == "" {
					change.AuthzEpoch = gen + ":9"
				}
				raw, err := json.Marshal(change)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "oversize" {
					raw = append(raw, strings.Repeat(" ", recordJournalMaxBytes)...)
				}
				if mode == "work-limit" {
					raw = append(raw, strings.Repeat(" ", 40<<10)...)
				}
				var seq any
				if offset > 0 {
					head = max(head, base+offset)
					seq = base + offset
				}
				exec(`INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,?,?,?,?)`, txID, id, seq, change.AuthzEpoch, raw, formatStoredTime(time.Now()))
				return txID
			}
			issue := RecordDelta{Key: RecordKey{"issues", "a"}, Version: "9", Deleted: true}
			project := RecordDelta{Key: RecordKey{"projects", "a"}, Version: "4"}
			change := CommittedChange{Records: []RecordDelta{issue}}
			auth := CommittedChange{Invalidations: []string{"authz"}}
			wantErr := errSearchJournalRebuild
			wantNext := base
			var want []RecordDelta
			var pending bool
			readCtx := ctx
			switch mode {
			case "batch", "batch-resume":
				var pending pendingRecordJournal
				for n := 0; n < 500; n++ {
					pending.add(RecordDelta{Key: RecordKey{"issues", fmt.Sprintf("i%04d", n)}, Version: "1"})
				}
				if pending.oversize || len(pending.change.Records) != 500 {
					t.Fatal("batch must fit one real journal transaction")
				}
				insert(1, pending.change)
				wantErr, wantNext, want = nil, base+1, pending.change.Records
				if mode == "batch-resume" {
					for i := int64(2); i <= 3; i++ {
						insert(i, pending.change)
					}
				}
			case "coalesce":
				insert(1, change)
				live := RecordDelta{Key: issue.Key, Version: "10"}
				insert(2, CommittedChange{Records: []RecordDelta{project, live, {Key: RecordKey{"teams", "t"}, Version: "2"}}, Invalidations: []string{"authz"}, AuthzEpoch: gen + ":10"})
				insert(3, change)
				wantErr, wantNext, want = nil, base+3, []RecordDelta{live, project}
			case "authz":
				insert(1, auth)
				wantErr, wantNext = nil, base+1
			case "pending", "pending-only", "stranded":
				if mode != "pending-only" {
					insert(1, change)
				}
				marker := insert(0, auth)
				wantErr = ErrRecordJournalCoverage
				if mode == "pending" || mode == "pending-only" {
					exec(`INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)`, id, marker, time.Now().UnixMilli())
					if f.dialect != "sqlite" {
						wantErr, wantNext, pending = nil, head, true
						if mode == "pending" {
							want = []RecordDelta{issue}
						}
					}
				}
			case "uncovered":
				exec(`INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, ws)
				wantErr = ErrRecordJournalCoverage
			case "pending-event":
				exec(`INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES('old',?,?)`, idgen.New("event"), id)
				wantErr = ErrRecordJournalCoverage
			case "generation":
				cursor.generation = "old"
			case "wrong-key":
				cursor.workspace += "-renamed"
			case "pruned", "at-floor":
				exec(`UPDATE workspace_record_journal_heads SET pruned=? WHERE workspace_id=?`, base, id)
				insert(1, change)
				if mode == "pruned" {
					cursor.after--
				} else {
					wantErr, wantNext, want = nil, base+1, []RecordDelta{issue}
				}
			case "ahead":
				cursor.after++
			case "first":
				insert(2, change)
			case "middle":
				insert(1, change)
				insert(3, change)
			case "tail":
				insert(1, change)
				head++
			case "duplicate":
				insert(1, change)
				insert(1, auth)
			case "workspace", "issues", "unknown":
				insert(1, change)
				insert(2, CommittedChange{Invalidations: []string{mode}})
			case "oversize":
				insert(1, change)
			case "old-epoch":
				change.AuthzEpoch = "old:9"
				insert(1, change)
			case "bad-id":
				change.TxID = "other"
				insert(1, change)
			case "bad-version":
				change.Records[0].Version = "-1"
				insert(1, change)
			case "cancelled":
				var cancel context.CancelFunc
				readCtx, cancel = context.WithCancel(ctx)
				cancel()
				wantErr = context.Canceled
			case "bounded", "boundary-duplicate", "work-limit":
				for i := int64(1); i <= 9; i++ {
					item := RecordDelta{Key: RecordKey{"documents", fmt.Sprint(i)}, Version: "1"}
					insert(i, CommittedChange{Records: []RecordDelta{item}})
					want = append(want, item)
					if mode == "boundary-duplicate" && i == 8 {
						insert(i, auth)
					}
				}
				if mode == "bounded" {
					wantErr, wantNext, want = nil, base+8, want[:8]
				}
			}
			exec(`UPDATE workspace_record_journal_heads SET head=? WHERE workspace_id=?`, head, id)
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			page, err := readSearchJournalPage(readCtx, tx, owner, cursor)
			if mode == "batch-resume" && err == nil {
				if page.next <= base || page.next >= head {
					t.Fatalf("expected a bounded prefix of the batches, got %d", page.next-base)
				}
				wantNext = page.next
				for cursor.after = page.next; cursor.after < head; {
					more, err := readSearchJournalPage(ctx, tx, owner, cursor)
					if err != nil || more.next <= cursor.after || more.next > head || !slices.Equal(more.records, want) {
						t.Fatalf("could not resume at %d: next=%d, %v", cursor.after, more.next, err)
					}
					cursor.after = more.next
				}
			}
			if mode == "work-limit" {
				n := page.next - base
				if n <= 0 || n >= 8 {
					t.Fatalf("work budget failed to bound page: %d", n)
				}
				wantErr, wantNext, want = nil, page.next, want[:n]
			}
			if !errors.Is(err, wantErr) {
				t.Fatalf("got %v, want %v", err, wantErr)
			}
			if err != nil {
				if page.next != 0 || page.head != 0 || page.pending || len(page.records) != 0 {
					t.Fatalf("partial page escaped: %+v", page)
				}
				return
			}
			if page.next != wantNext || page.head != head || page.pending != pending || !slices.Equal(page.records, want) {
				t.Fatalf("got %+v, want next=%d head=%d pending=%v records=%+v", page, wantNext, head, pending, want)
			}
			if mode == "bounded" {
				cursor.after = page.next
				last, err := readSearchJournalPage(ctx, tx, owner, cursor)
				if err != nil || last.next != head || len(last.records) != 1 || last.records[0].Key.ID != "9" {
					t.Fatalf("resume: %+v %v", last, err)
				}
			}
		})
	}
}
