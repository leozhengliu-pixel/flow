package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type searchSwitchHold struct{ held bool }

func (h *searchSwitchHold) HoldSearchJournal(ctx context.Context, s *SQLiteStore, key, id string) (func(), error) {
	if h.held || key == "" || id == "" || s == nil {
		return nil, ErrConcurrentWrite
	}
	h.held = true
	return func() { h.held = false }, nil
}

func certifiedSearchFixture(t *testing.T, f scaleFixture) searchJournalCheckpoint {
	t.Helper()
	ctx := t.Context()
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	rows, err := f.db.QueryContext(ctx, `SELECT field,record_key FROM metadata_search_documents WHERE workspace_key=?`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var keys []RecordKey
	for rows.Next() {
		var k RecordKey
		if err := rows.Scan(&k.Kind, &k.ID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		readSearchCopyFixture(t, f, k.Kind, k.ID).install(t, f, k.Kind, k.ID)
	}
	scaleHead(t, f)
	m := DatabaseMaintenance{store: f.SQLiteStore}
	if err := m.CertifySearchJournalBaseline(ctx, workspace, id); err != nil {
		t.Fatal(err)
	}
	return storedSearchJournalCheckpoint(t, f)
}

func TestSearchJournalSwitch(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	m := DatabaseMaintenance{store: f.SQLiteStore}
	hold := &searchSwitchHold{}
	c := certifiedSearchFixture(t, f)
	if err := m.ActivateSearchJournal(ctx, c.workspace, c.workspaceID, nil); !errors.Is(err, ErrRecordJournalUnavailable) {
		t.Fatal(err)
	}
	if err := m.ActivateSearchJournal(ctx, c.workspace, c.workspaceID, hold); err != nil {
		t.Fatal(err)
	}
	active := storedSearchJournalCheckpoint(t, f)
	if hold.held || active.searchJournalCursor != c.searchJournalCursor || !strings.HasPrefix(active.fence, searchAsyncPrefix) {
		t.Fatal("switch did not retain certificate position")
	}
	// Re-open detection must not repair a missing document before the worker.
	f.db.searchAsync.Store(false)
	if err := f.detectSearchJournal(ctx); err != nil || !f.db.searchAsync.Load() {
		t.Fatal("lost mode on restart", err)
	}
	const key = "switch-project"
	putSearchFixture(t, f, "projects", key, domain.Project{ID: key, Name: "New title"})
	issues := issueSearchProjectionIssues(f.data, 1)
	if err := f.ImportIssues(ctx, c.workspace, issues); err != nil {
		t.Fatal(err)
	}
	if err := f.migrateIssueSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.migrateMetadataSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	checkMetadataSearchCopy(t, f, "projects", key, searchCopyFixture{})
	checkIssueSearchCopy(t, f, issues[0].ID, searchCopyFixture{})
	scaleHead(t, f)
	if ok, err := f.consumeSearchJournal(ctx, c); ok || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale certificate advanced=%t err=%v", ok, err)
	}
	checkMetadataSearchCopy(t, f, "projects", key, searchCopyFixture{})
	if ok, err := f.consumeSearchJournal(ctx, active); !ok || err != nil {
		t.Fatalf("first page advanced=%t err=%v", ok, err)
	}
	next := storedSearchJournalCheckpoint(t, f)
	if !strings.HasPrefix(next.fence, searchAsyncPrefix) || next.fence == active.fence {
		t.Fatal("advance lost mode or reused fence")
	}
	old := readSearchCopyFixture(t, f, "projects", key)
	checkMetadataSearchCopy(t, f, "projects", key, old)
	checkIssueSearchCopy(t, f, issues[0].ID, readSearchCopyFixture(t, f, "issues", issues[0].ID))
	putSearchFixture(t, f, "projects", key, domain.Project{ID: key, Name: "Later title"})
	checkMetadataSearchCopy(t, f, "projects", key, old)
	scaleHead(t, f)
	if ok, err := f.consumeSearchJournal(ctx, next); !ok || err != nil {
		t.Fatalf("second page advanced=%t err=%v", ok, err)
	}
	updated := readSearchCopyFixture(t, f, "projects", key)
	if updated.version <= old.version || updated.text == old.text {
		t.Fatal("stalled update")
	}
	checkMetadataSearchCopy(t, f, "projects", key, updated)
	next = storedSearchJournalCheckpoint(t, f)
	tx := issueSearchApplyTx(t, f)
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, c.workspace, key); err != nil {
		t.Fatal(err)
	}
	if err := syncMetadataSearchDocument(ctx, tx, c.workspace, "projects", key, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkMetadataSearchCopy(t, f, "projects", key, updated)
	scaleHead(t, f)
	if ok, err := f.consumeSearchJournal(ctx, next); !ok || err != nil {
		t.Fatalf("delete page advanced=%t err=%v", ok, err)
	}
	checkMetadataSearchCopy(t, f, "projects", key, searchCopyFixture{})
}

func TestSearchJournalSwitchRejectsStaleBaseline(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	c := certifiedSearchFixture(t, f)
	hold := &searchSwitchHold{}
	m := DatabaseMaintenance{store: f.SQLiteStore}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'projects','orphan','bad')`, c.workspace); err != nil {
		t.Fatal(err)
	}
	if err := m.ActivateSearchJournal(ctx, c.workspace, c.workspaceID, hold); !errors.Is(err, errSearchJournalRebuild) {
		t.Fatal(err)
	}
	if hold.held || storedSearchJournalCheckpoint(t, f) != c {
		t.Fatal("failed activation became visible")
	}
	putSearchFixture(t, f, "projects", "still-sync", domain.Project{ID: "still-sync", Name: "Legacy"})
	readSearchCopyFixture(t, f, "projects", "still-sync")
}

func TestSearchJournalSwitchEvents(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	other, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Event isolation", idgen.New("events-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.DeleteWorkspace(ctx, other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	}()
	g := scaleFixture{f.SQLiteStore, other}
	for _, forceGo := range []bool{false, true} {
		if forceGo {
			f.setRecordJournalCommitHook(func(context.Context, *sqlTx, string, []RecordDelta) error { return nil })
			defer f.setRecordJournalCommitHook(nil)
		}
		a, b := issueSearchCursor(t, f), issueSearchCursor(t, g)
		tx := issueSearchApplyTx(t, f)
		defer tx.Rollback()
		scaleEvent(t, f, tx, []byte(`{}`))
		scaleEvent(t, g, tx, []byte(`{}`))
		key := idgen.New("mixed-")
		journalScalePut(t, tx, b.workspace, "projects", key, domain.Project{ID: key, Name: "Mixed"})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		scaleHead(t, f)
		scaleHead(t, g)
		public, err := f.ReadCommittedChanges(ctx, a.workspaceID, strconv.FormatInt(a.after, 10), 2, 4096)
		if err != nil || len(public.Transactions) != 1 || len(public.Transactions[0].Invalidations) != 1 || public.Transactions[0].Invalidations[0] != "workspace" {
			t.Fatal("lost public invalidation", err)
		}
		read := issueSearchApplyTx(t, f)
		defer read.Rollback()
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		first, err := readSearchJournalPage(ctx, read, owner, a)
		if err != nil || first.next != a.after+1 || len(first.records) != 0 {
			t.Fatalf("event only %+v err=%v", first, err)
		}
		second, err := readSearchJournalPage(ctx, read, owner, b)
		if err != nil || second.next != b.after+1 || len(second.records) != 1 || second.records[0].Key.ID != key {
			t.Fatalf("event and record %+v err=%v", second, err)
		}
		read.Rollback()
	}
}

func TestSearchJournalSwitchCoarse(t *testing.T) {
	for _, mode := range []string{"repair", "oversize", "dirty", "legacy", "event"} {
		p := pendingRecordJournal{change: CommittedChange{Invalidations: []string{"workspace"}}, events: []string{"e"}}
		switch mode {
		case "repair":
			p.oversize = true
		case "oversize":
			p.add(RecordDelta{Key: RecordKey{"projects", strings.Repeat("x", recordJournalMaxBytes)}})
		case "dirty":
			p.hasDirty = true
		case "legacy":
			p.events = nil
		}
		raw, err := p.marshal()
		if err != nil {
			t.Fatal(err)
		}
		var evidence struct {
			EventOnly bool `json:"eventOnly"`
		}
		if err := json.Unmarshal(raw, &evidence); err != nil || evidence.EventOnly != (mode == "event") {
			t.Fatalf("%s evidence=%t err=%v", mode, evidence.EventOnly, err)
		}
	}
}

func TestSearchJournalSwitchMove(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	m := DatabaseMaintenance{store: f.SQLiteStore}
	c := certifiedSearchFixture(t, f)
	if err := m.ActivateSearchJournal(ctx, c.workspace, c.workspaceID, &searchSwitchHold{}); err != nil {
		t.Fatal(err)
	}
	first := storedSearchJournalCheckpoint(t, f)
	// Keep an outstanding edit throughout a round trip. Even the original
	// key and sequence together must not authorize a pre-rename attempt.
	const key = "rename-pending"
	putSearchFixture(t, f, "projects", key, domain.Project{ID: key, Name: "Outstanding"})
	current := f.data.Workspace
	for _, to := range []string{idgen.New("renamed-"), c.workspace} {
		old := current.URLKey
		current.URLKey = to
		if _, err := f.UpdateWorkspace(ContextWithActor(ctx, f.data.Viewer), old, current); err != nil {
			t.Fatal(err)
		}
		moved := storedSearchJournalCheckpoint(t, f)
		if moved.workspace != to || moved.after != first.after || moved.fence == first.fence || !strings.HasPrefix(moved.fence, searchAsyncPrefix) {
			t.Fatal("failed move", moved)
		}
	}
	scaleHead(t, f)
	checkMetadataSearchCopy(t, f, "projects", key, searchCopyFixture{})
	if ok, err := f.consumeSearchJournal(ctx, first); ok || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("old owner advanced=%t err=%v", ok, err)
	}
	if ok, err := f.consumeSearchJournal(ctx, storedSearchJournalCheckpoint(t, f)); !ok || err != nil {
		t.Fatalf("new owner advanced=%t err=%v", ok, err)
	}
	checkMetadataSearchCopy(t, f, "projects", key, readSearchCopyFixture(t, f, "projects", key))
}

func TestSearchJournalSwitchGap(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	m := DatabaseMaintenance{store: f.SQLiteStore}
	c := certifiedSearchFixture(t, f)
	if err := m.ActivateSearchJournal(ctx, c.workspace, c.workspaceID, &searchSwitchHold{}); err != nil {
		t.Fatal(err)
	}
	active := storedSearchJournalCheckpoint(t, f)
	putSearchFixture(t, f, "projects", "pending", domain.Project{ID: "pending", Name: "Pending"})
	scaleHead(t, f)
	for _, mode := range []string{"coverage", "pruned", "generation", "rules"} {
		t.Run(mode, func(t *testing.T) {
			tx := issueSearchApplyTx(t, f)
			defer tx.Rollback()
			var err error
			want := errSearchJournalRebuild
			switch mode {
			case "coverage":
				_, err = tx.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, c.workspace)
				want = ErrRecordJournalCoverage
			case "pruned":
				_, err = tx.ExecContext(ctx, `UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?`, c.workspaceID)
			case "generation":
				_, err = tx.ExecContext(ctx, `UPDATE search_journal_checkpoints SET generation='mismatch' WHERE workspace_id=?`, c.workspaceID)
			case "rules":
				_, err = tx.ExecContext(ctx, `UPDATE search_journal_checkpoints SET rules='mismatch' WHERE workspace_id=?`, c.workspaceID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := syncMetadataSearchDocument(ctx, tx, c.workspace, "projects", "pending", []byte(`{"name":"invalid"}`)); !errors.Is(err, want) {
				t.Fatalf("got %v want %v", err, want)
			}
			if !errors.Is(tx.writeErr, want) {
				t.Fatal("failed probe left transaction writable")
			}
		})
	}
	if storedSearchJournalCheckpoint(t, f) != active {
		t.Fatal("failed check changed the cursor")
	}
	checkMetadataSearchCopy(t, f, "projects", "pending", searchCopyFixture{})
	if ok, err := f.consumeSearchJournal(ctx, active); !ok || err != nil {
		t.Fatalf("recovery advanced=%t err=%v", ok, err)
	}
}

func TestSearchJournalSwitchProjectProgress(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	c := certifiedSearchFixture(t, f)
	m := DatabaseMaintenance{store: f.SQLiteStore}
	if err := m.ActivateSearchJournal(ctx, c.workspace, c.workspaceID, &searchSwitchHold{}); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{32, legacyProjectDirectBytes + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			tx := issueSearchApplyTx(t, f)
			defer tx.Rollback()
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			if err := owner.reserve(ctx, 2<<20); err != nil {
				t.Fatal(err)
			}
			frames, err := newMetadataLogicalBuilder(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer frames.Close()
			description := strings.Repeat("x", size)
			node, err := frames.writeValue(reflect.ValueOf(description), 0, false)
			if err != nil {
				t.Fatal(err)
			}
			const key = "stream-project"
			header, err := json.Marshal(domain.Project{ID: key, Name: "Streamed"})
			if err != nil {
				t.Fatal(err)
			}
			probes := 0
			observed := WithSQLStatementObserver(ctx, func(sql string) {
				if strings.Contains(sql, "FROM search_journal_checkpoints c") {
					probes++
				}
				if strings.Contains(sql, "INSERT INTO metadata_search_documents") || strings.Contains(sql, "bounded_metadata_write_chunks(operation_id,part,seq,chunk) VALUES(?,1,") {
					t.Error("async write materialized a search copy")
				}
			})
			plan := legacyMetadataWritePlan{store: f.SQLiteStore, tx: tx, workspace: c.workspace, workspaceID: c.workspaceID, work: owner}
			if err := plan.persistProjectProgressRow(observed, owner, key, 0, header, node); err != nil {
				t.Fatal(err)
			}
			if probes != 1 || tx.metadataSQLStages != 0 {
				t.Fatalf("probes=%d open stages=%d", probes, tx.metadataSQLStages)
			}
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, c.workspace, key).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var got domain.Project
			if err := json.Unmarshal(raw, &got); err != nil || got.Description != description {
				t.Fatalf("canonical row changed: %v", err)
			}
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, c.workspace, key).Scan(&n); err != nil || n != 0 {
				t.Fatalf("trigger inserted copy n=%d err=%v", n, err)
			}
		})
	}
}
