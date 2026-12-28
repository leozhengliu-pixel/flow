package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func movedDocumentTables(t *testing.T, tx *sqlTx, ws domain.Workspace) map[string][][]string {
	t.Helper()
	tables := make(map[string][][]string)
	for name, q := range map[string]string{
		"answer":    "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id",
		"documents": "SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' ORDER BY collection_order,record_key",
		"versions":  "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key",
		"fields":    "SELECT field,version FROM metadata_field_versions WHERE workspace_key=? ORDER BY field",
		"history":   "SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id",
		"search":    "SELECT record_key,content FROM metadata_search_documents WHERE workspace_key=? AND field='documents' ORDER BY record_key",
		"counts":    "SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived",
	} {
		tables[name] = noticeResultRows(t, tx, ws.URLKey, q)
	}
	tables["epoch"] = noticeResultRows(t, tx, ws.ID, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?")
	return tables
}

// Each arm starts from the same SQL preimage and rolls back. The scalar
// arm passes the rebased changes straight to the original order lookup.
func TestMovedDocumentsDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace
	at := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	team := domain.Team{ID: "move-target", Key: "MOV", Name: "Destination"}
	state := domain.WorkflowState{ID: "move-todo", TeamID: team.ID, Name: "Todo", Type: "unstarted", Default: true}
	issue := domain.Issue{ID: "move-issue", Number: 913, Identifier: f.data.Teams[0].Key + "-913", Title: "Move", Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, Version: 3, CreatedAt: at, UpdatedAt: at}
	const count = 37
	const large = "move-033"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "move fixture"), ws.URLKey, "test.move_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, team)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: "public"}
		data.States = append(data.States, state)
		data.Issues = append(data.Issues, issue)
		for i := count; i >= 0; i-- {
			id := fmt.Sprintf("move-%03d", i)
			doc := domain.Document{ID: id, SlugID: id, Title: id, Content: "preserve " + id, IssueID: issue.ID, IssueTeamID: issue.Team.ID, InheritedTeamIDs: []string{issue.Team.ID}, Creator: issue.Creator, Version: 9, CreatedAt: at, UpdatedAt: at}
			if i == count {
				doc.IssueID = "other"
			}
			if id == large {
				doc.Content = strings.Repeat("wide", 20<<10)
			}
			data.Documents = append(data.Documents, doc)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repo := scaleIssuePersistenceView(t, f, true, false)
	before := scaleIssuePhysical(t, repo, ws.URLKey, "documents")
	old := scaleIssueNative(t, repo, ws.URLKey, "documents").([]domain.Document)
	// A peer has since edited a title without changing the issue attachment.
	pos := slices.IndexFunc(old, func(d domain.Document) bool { return d.ID == "move-010" })
	if pos < 0 {
		t.Fatal("missing peer document")
	}
	peer := old[pos]
	peer.Title = "Concurrent title"
	raw, err := json.Marshal(peer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='documents' AND record_key=?", raw, ws.URLKey, peer.ID); err != nil {
		t.Fatal(err)
	}
	baseline := scaleIssuePhysical(t, repo, ws.URLKey, "documents")
	moved := issue
	moved.Team, moved.State, moved.UpdatedAt = team, state, at.Add(time.Hour)
	moved.Version++
	var keys []RecordKey
	var selected domain.Bootstrap
	for _, doc := range old {
		if doc.IssueID == issue.ID {
			selected.Documents = append(selected.Documents, doc)
			keys = append(keys, RecordKey{"documents", doc.ID})
		}
	}
	if len(keys) != count {
		t.Fatalf("selected %d", len(keys))
	}
	next := slices.Clone(selected.Documents)
	for i := range next {
		next[i].IssueTeamID = team.ID
		next[i].InheritedTeamIDs = []string{team.ID}
	}
	type result struct {
		bytes   int
		journal CommittedChange
		tables  map[string][][]string
	}
	run := func(scalar bool, limit, packet int) result {
		t.Helper()
		var writes, orders, pages, largeSingles int
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if len(args) < 2 || args[1] != "documents" {
				return
			}
			switch {
			case strings.HasPrefix(q, "SELECT record_key,collection_order,") && strings.Contains(q, "FROM workspace_metadata_records WHERE"):
				pages++
			case strings.HasPrefix(q, "SELECT collection_order FROM workspace_metadata_records WHERE"):
				orders++
			case strings.HasPrefix(q, "INSERT INTO workspace_metadata_records("):
				writes++
				if len(args) == 5 && args[2] == large {
					largeSingles++
				}
			}
		})
		source, err := repo.retainMetadataLogicalSource(ctx, ws.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		inputs := &issueHotInputs{store: repo, source: source}
		defer inputs.close()
		repo.writeMu.Lock()
		defer repo.writeMu.Unlock()
		tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if packet > 0 {
			tx.importPacket = packet
		}
		if limit > 0 {
			tx.maxTransactionBytes = limit
		}
		if _, err := lockRecordRows(ctx, tx, ws.URLKey, keys, true); err != nil {
			t.Fatal(err)
		}
		if err := repo.writeIssueRecord(ctx, tx, ws.URLKey, moved, selected); err != nil {
			t.Fatal(err)
		}
		if scalar {
			base, after := selected, selected
			after.Documents, _ = documentScopes(selected.Documents, next)
			if err := repo.rebaseIssueMetadata(ctx, tx, ws.URLKey, &base, &after, []domain.Issue{issue}, []domain.Issue{moved}); err != nil {
				t.Fatal(err)
			}
			changes, e := selectedIssueMetadataChanges(base, after, keys)
			if e != nil {
				t.Fatal(e)
			}
			err = writeMetadataRecordUpserts(ctx, tx, ws.URLKey, changes)
		} else {
			var publication *metadataLogicalPublication
			publication, err = repo.persistSelectedIssueMetadata(ctx, tx, ws.URLKey, selected, []domain.Issue{issue}, []domain.Issue{moved}, next, inputs)
			defer publication.Close()
		}
		if limit > 0 {
			if !errors.Is(err, ErrTransactionWriteBudget) || writes == 0 {
				t.Fatalf("late refusal scalar=%t writes=%d err=%v", scalar, writes, err)
			}
			return result{}
		}
		if err != nil {
			t.Fatal(err)
		}
		if largeSingles != 1 || scalar && (writes != count || orders != count) || !scalar && (pages != 1 || orders != 0) {
			t.Fatalf("scalar=%t writes=%d large=%d orders=%d pages=%d", scalar, writes, largeSingles, orders, pages)
		}
		if !scalar {
			singles := tx.dialect == "sqlite" || tx.dialect == "mysql" && tx.importPacket < 4<<20
			if singles && writes != count || !singles && writes >= count {
				t.Fatalf("single writes=%t, got %d writes", singles, writes)
			}
		}
		got := result{bytes: tx.writtenBytes}
		payload, prior, err := issueUpdateEventFields(ctx, nil, issue, moved, domain.IssueUpdateInput{TeamID: &team.ID}, true)
		if err != nil {
			t.Fatal(err)
		}
		event := domainEventRow{ID: "event-" + ws.URLKey, Type: "issue.updated", AggregateID: issue.ID, Payload: payload, PreviousValues: prior, CreatedAt: moved.UpdatedAt.Format(time.RFC3339Nano), WorkspaceID: ws.ID, WorkspaceKey: ws.URLKey}
		if _, err := insertDomainEvent(ctx, tx, event); err != nil {
			t.Fatal(err)
		}
		if err := tx.flushRecordJournal(); err != nil {
			t.Fatal(err)
		}
		if err := tx.flushIssueCounts(); err != nil {
			t.Fatal(err)
		}
		var journal []byte
		if err := tx.QueryRowContext(ctx, `SELECT j.payload FROM domain_events d LEFT JOIN record_journal_events e ON e.event_id=d.id AND e.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(e.journal_id,`+singleJournalID(repo, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.id=?`, event.ID).Scan(&journal); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(journal, &got.journal); err != nil {
			t.Fatal(err)
		}
		got.journal.TxID = ""
		got.tables = movedDocumentTables(t, tx, ws)
		got.tables["event"] = noticeResultRows(t, tx, event.ID, "SELECT event_type,aggregate_id,payload,previous_values FROM domain_events WHERE id=?")
		if len(got.tables["event"]) != 1 || len(got.tables["history"]) == 0 || len(got.tables["counts"]) == 0 || len(got.tables["documents"]) != len(before.Rows) {
			t.Fatal("incomplete move")
		}
		for i, row := range got.tables["documents"] {
			var doc domain.Document
			if err := json.Unmarshal([]byte(row[2]), &doc); err != nil {
				t.Fatal(err)
			}
			if row[0] != before.Rows[i].Key || row[1] != fmt.Sprint(before.Rows[i].Order) {
				t.Fatal("collection order changed", doc.ID)
			}
			if doc.IssueID != issue.ID {
				if row[2] != string(before.Rows[i].Raw) {
					t.Fatal("unrelated document changed", doc.ID)
				}
				continue
			}
			if doc.IssueTeamID != team.ID || !slices.Equal(doc.InheritedTeamIDs, []string{team.ID}) || doc.Version != 9 || doc.ID == peer.ID && doc.Title != peer.Title || doc.ID == large && len(doc.Content) != 80<<10 {
				t.Fatal("moved document changed", doc.ID)
			}
		}
		return got
	}
	want := run(true, 0, 0)
	compare := func(got result) {
		t.Helper()
		if got.bytes != want.bytes {
			t.Errorf("charged %d bytes, singles %d", got.bytes, want.bytes)
		}
		if !reflect.DeepEqual(want.journal, got.journal) {
			t.Error("journal differs from single writes")
		}
		for name, rows := range want.tables {
			if !reflect.DeepEqual(rows, got.tables[name]) {
				t.Errorf("%s differs from single writes", name)
			}
		}
	}
	compare(run(false, 0, 0))
	if repo.dialect == "mysql" {
		compare(run(false, 0, 1024))
	}
	for _, scalar := range []bool{true, false} {
		run(scalar, want.bytes-1, 0)
		if !reflect.DeepEqual(scaleIssuePhysical(t, repo, ws.URLKey, "documents"), baseline) {
			t.Fatal("refused move changed documents")
		}
	}
}

func TestMovedDocumentsDeletionAndRollback(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	ws := f.data.Workspace
	issue := f.seedIssue(t, "move-attachments", 9462, nil)
	const count = 37
	const deleted = "attached-12"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "move fixture"), ws.URLKey, "test.documents", "", nil, func(data *domain.Bootstrap) error {
		for i := range count {
			id := fmt.Sprintf("attached-%02d", i)
			data.Documents = append(data.Documents, domain.Document{
				ID: id, SlugID: id, Title: id, Content: "Body " + id, Version: 7, Creator: f.member,
				IssueID: issue.ID, IssueTeamID: f.teamA.ID, InheritedTeamIDs: []string{f.teamA.ID},
				CreatedAt: issue.CreatedAt, UpdatedAt: issue.CreatedAt,
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.reloadView(t)
	move := func(ctx context.Context) (domain.Issue, error) {
		input := domain.IssueUpdateInput{TeamID: &f.teamB.ID, StateID: &f.stateB1.ID}
		return f.view.UpdateIssueRecord(WithIssueRenumbering(ctx), ws.URLKey, issue.ID, &issue.Version, IssueMutationScope{Payload: input}, func(data *domain.Bootstrap, item *domain.Issue) error {
			item.Team, item.State = f.teamB, f.stateB1
			item.Number = data.NextIssueNumber
			item.Identifier = fmt.Sprintf("%s-%d", item.Team.Key, item.Number)
			for i := range data.Documents {
				doc := &data.Documents[i]
				if doc.IssueID == item.ID {
					doc.IssueTeamID, doc.InheritedTeamIDs = item.Team.ID, []string{item.Team.ID}
				}
			}
			return nil
		})
	}

	t.Run("search in second group", func(t *testing.T) {
		// Make earlier search writes observable even though the team is
		// normally absent from the indexed text.
		result, err := f.db.ExecContext(t.Context(), "UPDATE metadata_search_documents SET content='before move' WHERE workspace_key=? AND field='documents' AND record_key LIKE 'attached-%'", ws.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != count {
			t.Fatalf("prepared %d search rows, want %d: %v", n, count, err)
		}
		snapshot := func() map[string][][]string {
			t.Helper()
			tx := beginFenceTx(t, f.SQLiteStore)
			defer tx.Rollback()
			tables := movedDocumentTables(t, tx, ws)
			tables["sequence"] = noticeResultRows(t, tx, ws.URLKey, "SELECT last_number FROM issue_number_sequences WHERE workspace_key=?")
			tables["events"] = noticeResultRows(t, tx, ws.ID, "SELECT id,event_type,aggregate_id FROM domain_events WHERE workspace_id=? ORDER BY id")
			tables["journal"] = noticeResultRows(t, tx, ws.ID, "SELECT id,payload FROM record_journal WHERE workspace_id=? ORDER BY id")
			tables["catalog"] = noticeResultRows(t, tx, ws.URLKey, "SELECT record_key,summary FROM metadata_catalog WHERE workspace_key=? AND field='documents' ORDER BY record_key")
			return tables
		}
		before := snapshot()
		// Use the fixture's prepared statement cache to make just the 34th
		// search upsert violate record_key's NOT NULL constraint. The writer
		// still owns the transaction and handles the driver's error.
		search := metadataSQLStageLegacySearchSQL(f.dialect)
		fault := strings.Replace(search, "VALUES(?,?,?,?)", "VALUES(?,?,NULLIF(?,'attached-33'),?)", 1)
		stmt, err := f.db.PrepareContext(t.Context(), rewriteSQL(fault, f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		original := f.db.journalWrites
		defer func() { f.db.journalWrites = original }()
		prepared := make(map[string]*sql.Stmt, len(original)+1)
		maps.Copy(prepared, original)
		prepared[search] = stmt
		f.db.journalWrites = prepared

		var groups []int
		var searches []string
		ctx := WithSQLStatementArgsObserverForTesting(f.authCtx(t), func(q string, args []any) {
			if len(args) < 3 || args[1] != "documents" {
				return
			}
			switch {
			case strings.HasPrefix(q, "INSERT INTO workspace_metadata_records("):
				groups = append(groups, len(args)/5)
			case q == search:
				searches = append(searches, args[2].(string))
			}
		})
		_, err = move(ctx)
		want := map[string]string{"sqlite": "sqlite_1299", "mysql": "mysql_1048", "postgres": "postgres_23502"}[f.dialect]
		if err == nil || len(searches) != 34 || searches[33] != "attached-33" || DatabaseErrorCode(err) != want {
			t.Fatalf("search fault: groups=%v searches=%v code=%s err=%v", groups, searches, DatabaseErrorCode(err), err)
		}
		grouped := f.dialect != "sqlite"
		if f.dialect == "mysql" {
			var packet int
			if err := f.db.QueryRowContext(t.Context(), "SELECT @@SESSION.max_allowed_packet").Scan(&packet); err != nil {
				t.Fatal(err)
			}
			grouped = packet >= 4<<20
		}
		if grouped && !slices.Equal(groups, []int{32, count - 32}) || !grouped && len(groups) != 34 {
			t.Errorf("canonical groups before search failure: %v", groups)
		}
		after := snapshot()
		for name, rows := range before {
			if !reflect.DeepEqual(rows, after[name]) {
				t.Errorf("%s changed after failed search write", name)
			}
		}
	})

	t.Run("deleted before lock", func(t *testing.T) {
		before := scaleIssuePhysical(t, f.view, ws.URLKey, "documents")
		orders := make(map[string]int)
		for _, row := range before.Rows {
			orders[row.Key] = row.Order
		}
		if _, ok := orders[deleted]; !ok {
			t.Fatal("missing attachment before deletion")
		}
		delete(orders, deleted)
		removed, planned := false, false
		remove := func() {
			t.Helper()
			tx := beginFenceTx(t, f.SQLiteStore)
			defer tx.Rollback()
			if err := deleteMetadataRecordRow(t.Context(), tx, ws.URLKey, metadataRecordKey{"documents", deleted}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			removed = true
		}
		// The selected writer starts with the installed attachments. SQLite
		// needs the peer deletion committed before the writer opens its snapshot.
		if f.dialect == "sqlite" {
			remove()
		}
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if len(args) < 3 || args[1] != "documents" {
				return
			}
			if !removed && strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.HasSuffix(q, " FOR UPDATE") && slices.Contains(args, any(deleted)) {
				remove()
			}
			if strings.HasPrefix(q, "SELECT record_key,collection_order,") && slices.Contains(args, any(deleted)) {
				planned = true
			}
			if strings.HasPrefix(q, "INSERT INTO ") && slices.Contains(args, any(deleted)) {
				t.Errorf("wrote deleted attachment: %s", q)
			}
		})
		got, err := move(ctx)
		if err != nil || !removed || !planned || got.Team.ID != f.teamB.ID || got.Version != issue.Version+1 {
			t.Fatalf("move: deleted=%t planned=%t team=%q version=%d err=%v", removed, planned, got.Team.ID, got.Version, err)
		}
		after := scaleIssuePhysical(t, f.view, ws.URLKey, "documents")
		if len(after.Rows) != len(orders) {
			t.Fatalf("stored %d documents, want %d", len(after.Rows), len(orders))
		}
		if _, gone, err := f.RecordVersion(t.Context(), ws.URLKey, RecordKey{"documents", deleted}); err != nil || !gone {
			t.Fatalf("attachment tombstone=%t err=%v", gone, err)
		}
		var indexed int
		err = f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='documents' AND record_key=?", ws.URLKey, deleted).Scan(&indexed)
		if err != nil || indexed != 0 {
			t.Fatalf("removed attachment: search rows=%d err=%v", indexed, err)
		}
		moved := 0
		for _, row := range after.Rows {
			var doc domain.Document
			order, ok := orders[row.Key]
			if !ok || row.Order != order || json.Unmarshal(row.Raw, &doc) != nil || doc.ID != row.Key {
				t.Fatalf("unexpected document %s at order %d", row.Key, row.Order)
			}
			if doc.IssueID == issue.ID {
				moved++
				if doc.IssueTeamID != f.teamB.ID || !slices.Equal(doc.InheritedTeamIDs, []string{f.teamB.ID}) || doc.Version != 7 || doc.Content != "Body "+row.Key {
					t.Errorf("moved document %s: %s", row.Key, row.Raw)
				}
			}
		}
		if moved != count-1 {
			t.Fatalf("moved %d surviving attachments", moved)
		}
	})
}
