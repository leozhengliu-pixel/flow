package store

import (
	"bytes"
	"database/sql"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestTypedAggregateFieldMigration(t *testing.T) {
	ctx := t.Context()
	config := preparationDatabase(t)
	old := openPreparationDatabase(t, config)
	defer old.Close()
	// Recreate the previous schema in an isolated database. Simulate both
	// a clean upgrade and a restart between ADD COLUMN and its version row.
	if _, err := old.db.ExecContext(ctx, "ALTER TABLE domain_events DROP COLUMN aggregate_field"); err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.ExecContext(ctx, `INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at)
		VALUES('evt_prior','issue.updated','issue_old',?,?)`, []byte("{}"), formatStoredTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := old.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=54"); err != nil {
			t.Fatal(err)
		}
		if err := old.migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if applied, err := old.migrationApplied(ctx, 54); err != nil || !applied {
			t.Fatalf("migration 54: applied=%v, err=%v", applied, err)
		}
		var field sql.NullString
		if err := old.db.QueryRowContext(ctx, "SELECT aggregate_field FROM domain_events WHERE id='evt_prior'").Scan(&field); err != nil || field.Valid {
			t.Fatalf("old event must remain untyped: field=%v err=%v", field, err)
		}
	}
}

func TestTypedAggregateFieldScopedWriter(t *testing.T) {
	ctx := t.Context()
	f := journalScaleDatabase(t)
	workspace, id := f.data.Workspace.URLKey, idgen.New("imported-")
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "workspace fixture"), "customEmojis"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.CustomEmojis = []domain.CustomEmoji{{ID: id, Name: "Before"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	scope := MetadataRecordScope{Write: []RecordKey{{"customEmojis", id}}}
	if err := view.MutateWorkspaceScoped(ctx, workspace, "custom_emoji.updated", id, nil, scope, func(data *domain.Bootstrap) error {
		data.CustomEmojis[0].Name = "After"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var field sql.NullString
	if err := f.db.QueryRowContext(ctx, `SELECT aggregate_field FROM domain_events
		WHERE workspace_id=? AND event_type='custom_emoji.updated' AND aggregate_id=?`, f.data.Workspace.ID, id).Scan(&field); err != nil || !field.Valid || field.String != "customEmojis" {
		t.Fatalf("scoped event field=%v err=%v", field, err)
	}
}

func TestTypedAggregateFieldDeletionFallsBackToNested(t *testing.T) {
	ctx := t.Context()
	f := journalScaleDatabase(t)
	workspace, id := f.data.Workspace.URLKey, idgen.New("custom_emoji_")
	fixture := WithMetadataFields(WithColdWork(ctx, "workspace fixture"), "customEmojis", "documents")
	if err := f.MutateWorkspace(fixture, workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.CustomEmojis = []domain.CustomEmoji{{ID: id, Name: "Before"}}
		data.Documents = []domain.Document{{ID: idgen.New("document_"), Title: "Collision", Creator: f.data.Viewer, ContentData: map[string]any{"id": id, "marker": "nested fallback"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var payload []byte
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.AggregateID == id {
			payload = bytes.Clone(event.Payload)
		}
	})
	scope := MetadataRecordScope{Write: []RecordKey{{"customEmojis", id}}}
	if err := view.MutateWorkspaceScoped(ctx, workspace, "custom_emoji.deleted", id, nil, scope, func(data *domain.Bootstrap) error {
		data.CustomEmojis = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(payload, []byte("nested fallback")) {
		t.Fatalf("expected the legacy nested winner, got %s", payload)
	}
	var field sql.NullString
	if err := f.db.QueryRowContext(ctx, `SELECT aggregate_field FROM domain_events
		WHERE workspace_id=? AND event_type='custom_emoji.deleted' AND aggregate_id=?`, f.data.Workspace.ID, id).Scan(&field); err != nil || field.Valid {
		t.Fatalf("nested fallback must remain untyped: field=%v err=%v", field, err)
	}
}

func TestTypedAggregateFieldInsert(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	type fieldCase struct {
		event, id, want string
		write, read     []RecordKey
	}
	cases := []fieldCase{
		{"issue.suggestions_generated", "issue_suggestions_batch", "external", []RecordKey{{"issues", "issue_suggestions_batch"}}, nil},
		{"issue.suggestions_generated", "imported", "issues", nil, nil},
		{"issue.reaction_toggled", "issue_42", "issues", nil, nil},
		{"issue.link_created", "issue_chat_42", "issues", nil, nil},
		{"issue.reaction_toggled", "imported", "", []RecordKey{{"issues", "imported"}}, nil},
		{"issue.link_created", "imported", "", []RecordKey{{"issues", "imported"}}, nil},
		{"issue.reaction_toggled", "issue_sla_42", "", nil, nil},
		{"issue.link_created", "issue_suggestion_42", "", nil, nil},
		{"integration.updated", "chat_1", "integrationConnections", nil, nil},
		{"integration.updated", "legacy", "", []RecordKey{{"integrationConnections", "legacy"}}, nil},
		{"integration.updated", "state_45", "", []RecordKey{{"states", "state_45"}}, nil},
		{"project.updated", "imported", "projects", []RecordKey{{"labels", "imported"}}, nil},
		{"label.updated", "state_1", "", []RecordKey{{"labels", "state_1"}}, nil},
		{"label.updated", "label_1", "", []RecordKey{{"labels", "label_1"}}, []RecordKey{{"users", "label_1"}}},
		{"label.updated", "label_2", "", nil, []RecordKey{{"labels", "label_2"}}},
		{"label.updated", "label_3", "", nil, nil},
		{"project.updated", "", "", nil, nil},
	}
	for _, batch := range batchPublicationCases {
		cases = append(cases, fieldCase{event: batch.event, id: batch.id})
	}
	for _, tc := range cases {
		row := domainEventRow{ID: idgen.New("evt_"), Type: tc.event, AggregateID: tc.id, Payload: []byte("{}"), CreatedAt: formatStoredTime(time.Now()), WorkspaceID: f.data.Workspace.ID}
		writer := WithMetadataRecords(ctx, MetadataRecordScope{Read: tc.read, Write: tc.write})
		if _, err := insertDomainEvent(writer, tx, row); err != nil {
			t.Fatal(err)
		}
		var field sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT aggregate_field FROM domain_events WHERE id=?", row.ID).Scan(&field); err != nil {
			t.Fatal(err)
		}
		if field.String != tc.want || field.Valid != (tc.want != "") {
			t.Errorf("%s %q field=%v want %q", tc.event, tc.id, field, tc.want)
		}
	}
}
