package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestLabelDeletionCatalogDifferential(t *testing.T) {
	t.Run("issue", func(t *testing.T) { checkLabelCatalogDeletion(t, "issue", false) })
	t.Run("project", func(t *testing.T) { checkLabelCatalogDeletion(t, "project", false) })
	t.Run("project-group", func(t *testing.T) { checkLabelCatalogDeletion(t, "project", true) })
}

func checkLabelCatalogDeletion(t *testing.T, resource string, group bool) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace
	const remove, sibling = "catalog-remove", "catalog-sibling"
	const count = 145
	seed := projectFixtureTx(t, f)
	label := domain.IssueLabel{ID: remove, Name: remove, Scope: "Workspace", ResourceType: resource}
	eventType, target, mutate := "label.deleted", remove, removeTestLabel(remove)
	dirtyCount := count + 1
	if resource == "project" {
		journalScalePut(t, seed, ws.URLKey, "labels", "keep", domain.IssueLabel{ID: "keep", Name: "Keep", Scope: "Workspace", ResourceType: resource})
	}
	if group {
		eventType, target = "label_group.deleted", "catalog-group"
		dirtyCount += 2 // The group and its second child.
		label.GroupID = target
		journalScalePut(t, seed, ws.URLKey, "labelGroups", target, domain.LabelGroup{ID: target, Name: target, Scope: "Workspace", ResourceType: resource})
		journalScalePut(t, seed, ws.URLKey, "labels", sibling, domain.IssueLabel{ID: sibling, Name: sibling, GroupID: target, Scope: "Workspace", ResourceType: resource})
		mutate = func(data *domain.Bootstrap) error {
			if len(data.LabelGroups) != 1 || data.LabelGroups[0].ID != target || len(data.Labels) != 2 {
				return errors.New("missing group or children")
			}
			data.LabelGroups, data.Labels = nil, nil
			for i := range data.Projects {
				p := &data.Projects[i]
				p.LabelIDs = slices.DeleteFunc(p.LabelIDs, func(id string) bool { return id == remove || id == sibling })
			}
			return nil
		}
	}
	journalScalePut(t, seed, ws.URLKey, "labels", remove, label)
	for i := range count {
		id := fmt.Sprintf("catalog-project-%03d", i)
		p := domain.Project{ID: id, SlugID: id, Name: id, LabelIDs: []string{remove, "keep"}, TeamIDs: []string{f.data.Teams[0].ID}}
		if resource == "issue" {
			p.LabelIDs = append(p.LabelIDs, "keep")
		}
		if group && i%2 == 1 {
			p.LabelIDs[0] = sibling
		}
		switch i {
		case 15:
			p.Name = strings.Repeat("x", metadataSummaryMaxBytes+1)
		case 42:
			for j := range 150 {
				p.MemberIDs = append(p.MemberIDs, fmt.Sprintf("member-%03d", j))
			}
		case 128:
			p.Description = strings.Repeat("y", 8192)
		}
		journalScalePut(t, seed, ws.URLKey, "projects", id, p)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	scaleFinish(t, f.SQLiteStore, ws.URLKey, "projects")
	// One old omission clears. The oversized name remains omitted.
	for _, q := range []string{
		"UPDATE metadata_catalog SET omitted=1 WHERE workspace_key=? AND field='projects' AND record_key='catalog-project-016'",
		"UPDATE metadata_catalog_collections SET omissions=2 WHERE workspace_key=? AND field='projects'",
	} {
		if _, err := f.db.ExecContext(t.Context(), q, ws.URLKey); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(tx *sqlTx) [][][]string {
		return [][][]string{
			noticeResultRows(t, tx, ws.URLKey, "SELECT * FROM metadata_catalog WHERE workspace_key=? ORDER BY field,record_key"),
			noticeResultRows(t, tx, ws.URLKey, "SELECT * FROM metadata_catalog_relations WHERE workspace_key=? ORDER BY field,record_key,relation,value_hash"),
			noticeResultRows(t, tx, ws.URLKey, "SELECT field,last_record_key,started,phase,omissions,digest FROM metadata_catalog_collections WHERE workspace_key=? ORDER BY field"),
			noticeResultRows(t, tx, ws.URLKey, "SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field,record_key"),
			noticeResultRows(t, tx, ws.URLKey, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"),
		}
	}
	preimage := func() [][][]string {
		tx := projectFixtureTx(t, f)
		defer tx.Rollback()
		return append(snapshot(tx), noticeResultRows(t, tx, ws.URLKey, "SELECT field,revision FROM metadata_catalog_collections WHERE workspace_key=? ORDER BY field"))
	}
	before, head := preimage(), scaleHead(t, f)
	type result struct {
		rows   [][][]string
		change CommittedChange
		bytes  int
	}
	var point result
	modes := []string{"batch", "hook", "repair", "budget"}
	if f.dialect == "mysql" {
		modes = append(modes, "packet")
	}
	run := func(t *testing.T, mode string) {
		t.Helper()
		var groups, singles, packets, hooks int
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if q == "SELECT @@SESSION.max_allowed_packet" {
				packets++
			}
			if strings.HasPrefix(q, metadataCatalogInsert) && args[1] == "projects" {
				if len(args) == 11 {
					singles++
				} else {
					groups++
				}
			}
		})
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		event, changes, job, err := f.labelDeletionWrite(ctx, tx, ws.URLKey, eventType, target, group, mutate, nil, nil)
		cascade := resource == "issue"
		if err != nil || len(changes["projects"]) != count || (job != nil) != cascade {
			t.Fatalf("changed %d projects, cascade=%t: %v", len(changes["projects"]), job != nil, err)
		}
		if err := insertLabelDeletionEvent(ctx, tx, event, ws.URLKey, ws.ID, job); err != nil {
			t.Fatal(err)
		}
		if tx.cacheRevisions[cacheRevisionKey{ws.URLKey, cacheKindIssueLabelVisibility}] != cascade ||
			tx.cacheRevisions[cacheRevisionKey{ws.URLKey, cacheKindIssues}] == cascade {
			t.Fatalf("unexpected cache revisions: %v", tx.cacheRevisions)
		}
		start := tx.writtenBytes
		switch mode {
		case "point":
			// An empty input map retains the same canonical reads and checkpoint
			// reuse while selecting the individual catalog writer.
			tx.journalCatalogInputs = map[recordJournalDirty]recordJournalCatalogInput{}
		case "packet":
			tx.importPacket = 16 << 10
		case "hook":
			f.setRecordJournalCommitHook(func(_ context.Context, _ *sqlTx, _ string, d []RecordDelta) error { hooks += len(d); return nil })
			defer f.setRecordJournalCommitHook(nil)
		case "repair":
			tx.journalRepair = true
		case "budget":
			tx.maxTransactionBytes = start + 32<<10
			if err := tx.flushRecordJournal(); err != nil {
				t.Fatal(err)
			}
			left := noticeResultRows(t, tx, tx.journalToken, "SELECT record_key FROM record_journal_dirty WHERE tx_id=?")
			if groups != 0 || singles == 0 || len(left) != dirtyCount || tx.writtenBytes != start {
				t.Fatalf("budget: groups=%d singles=%d dirty=%d charge=%d", groups, singles, len(left), tx.writtenBytes-start)
			}
			return
		}
		stop := errors.New("stop after catalog writes")
		var got result
		err = tx.commitChecked(nil, func() error {
			got.rows, got.bytes = snapshot(tx), tx.writtenBytes-start
			_, revision, omissions, err := f.catalogPageStamp(ctx, tx, ws.URLKey, "projects")
			if err != nil || revision != tx.journalToken || omissions != 1 {
				t.Fatalf("project checkpoint: omissions=%d: %v", omissions, err)
			}
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT j.payload FROM record_journal j JOIN record_journal_events e ON e.journal_id=j.id WHERE e.event_id=?", event.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &got.change); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(got.change.Invalidations, "issues") != cascade {
				t.Fatalf("unexpected journal invalidations: %v", got.change.Invalidations)
			}
			got.change.TxID = ""
			return stop
		})
		if !errors.Is(err, stop) || !reflect.DeepEqual(preimage(), before) || head != scaleHead(t, f) {
			t.Fatalf("rollback changed the preimage or journal: %v", err)
		}
		if mode == "batch" {
			if groups == 0 || f.dialect == "mysql" && packets != 1 {
				t.Fatalf("groups=%d packet reads=%d", groups, packets)
			}
		} else if groups != 0 || singles != count || mode == "hook" && hooks != dirtyCount {
			t.Fatalf("groups=%d singles=%d hooks=%d", groups, singles, hooks)
		}
		if mode == "point" {
			point = got
		} else if !reflect.DeepEqual(got.rows, point.rows) ||
			mode != "repair" && !reflect.DeepEqual(got.change, point.change) ||
			(mode == "batch" || mode == "packet") && got.bytes != point.bytes {
			t.Fatalf("catalog, journal or charge differs from single writes: bytes=%d want %d", got.bytes, point.bytes)
		}
	}
	run(t, "point")
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) { run(t, mode) })
	}
}

func TestLabelDeletionCatalogRange(t *testing.T) {
	tx := &sqlTx{labelDeletionWorkspace: "ws"}
	page := make([]recordJournalEntry, 14)
	page[0].field, page[13].field = "labels", "savedViews"
	for i := 1; i <= 12; i++ {
		page[i] = recordJournalEntry{
			recordJournalDirty: recordJournalDirty{"ws", "projects", fmt.Sprintf("p%02d", i), "workspace_metadata_records"},
			version:            sql.NullInt64{Int64: 1, Valid: true}, deleted: sql.NullInt64{Valid: true},
		}
	}
	if start, end := tx.labelCatalogRange(page); start != 1 || end != 13 {
		t.Fatalf("project interval [%d,%d)", start, end)
	}
	for _, change := range []func(*recordJournalEntry){
		func(e *recordJournalEntry) { e.id = "" },
		func(e *recordJournalEntry) { e.id = "p05" },
		func(e *recordJournalEntry) { e.id = "p04" },
		func(e *recordJournalEntry) { e.id = "p06\x00" },
		func(e *recordJournalEntry) { e.id = strings.Repeat("x", 192) },
		func(e *recordJournalEntry) { e.workspace = "elsewhere" },
		func(e *recordJournalEntry) { e.field = "labels" },
		func(e *recordJournalEntry) { e.source = "workspace_states" },
		func(e *recordJournalEntry) { e.version.Valid = false },
		func(e *recordJournalEntry) { e.deleted.Int64 = 1 },
	} {
		original := page[6]
		change(&page[6])
		if start, end := tx.labelCatalogRange(page); start != end {
			t.Errorf("accepted unexpected entry %+v", page[6])
		}
		page[6] = original
	}
}
