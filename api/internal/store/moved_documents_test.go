package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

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
		got := result{bytes: tx.writtenBytes, tables: map[string][][]string{}}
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
		for name, q := range map[string]string{
			"answer":    "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id",
			"documents": "SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' ORDER BY collection_order,record_key",
			"versions":  "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key",
			"fields":    "SELECT field,version FROM metadata_field_versions WHERE workspace_key=? ORDER BY field",
			"history":   "SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id",
			"search":    "SELECT record_key,content FROM metadata_search_documents WHERE workspace_key=? AND field='documents' ORDER BY record_key",
			"counts":    "SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived",
		} {
			got.tables[name] = noticeResultRows(t, tx, ws.URLKey, q)
		}
		got.tables["epoch"] = noticeResultRows(t, tx, ws.ID, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?")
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
