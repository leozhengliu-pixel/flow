package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueSequenceAfterBatchRows(t *testing.T) {
	f, view, src, _ := issueBatchTargetFixture(t)
	ctx := WithIssueRenumbering(ContextWithActor(t.Context(), f.data.Viewer))
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	team := f.data.Teams[0].ID
	update := domain.IssueUpdateInput{TeamID: &team}
	ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, src.ID), update)
	rows, sequence := false, false
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "END,collection_order,") && strings.Contains(q, "FROM issue_records") && (f.dialect == "sqlite" || strings.HasSuffix(q, " FOR UPDATE")) {
			rows = true
		}
		if strings.Contains(q, "INTO issue_number_sequences") {
			if !rows {
				t.Error("number reserved before batch rows")
			}
			sequence = true
		}
	})
	stop := errors.New("end batch")
	err := view.mutateBoundedIssueBatch(ctx, f.data.Workspace.URLKey, "issue.batch_updated", domain.BatchIssueUpdateInput{IssueIDs: []string{src.ID}, Update: update}, func(*domain.Bootstrap) (string, error) { return "", stop })
	if !errors.Is(err, stop) || !sequence {
		t.Fatalf("sequence %v, error %v", sequence, err)
	}
}

func TestTeamPurgeLocksBeforePolicy(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	issues, policy := false, false
	ctx := WithSQLStatementObserver(WithColdWork(t.Context(), "team fixture"), func(q string) {
		if strings.Contains(q, "SELECT id,project_id,assignee_id,state_id,state_type,priority,archived FROM issue_records") {
			issues = true
		}
		if strings.Contains(q, "DELETE FROM workspace_metadata_records") {
			if !issues {
				t.Error("policy write before team issue selection")
			}
			policy = true
		}
	})
	if err := f.MutateWorkspace(ctx, f.data.Workspace.URLKey, "team.deleted", src.Team.ID, nil, func(data *domain.Bootstrap) error { return ApplyTeamDeletion(data, src.Team.ID) }); err != nil {
		t.Fatal(err)
	}
	if !issues || !policy {
		t.Fatalf("issue scan %v, policy change %v", issues, policy)
	}
}

func TestTeamPurgeWorkAdmission(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	ws := f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	before := view.MetadataWorkUsedForTesting()
	// Leave room for fixed scratch, but not the first issue. No metadata
	// changes are needed to exercise the scan in this rollback-only call.
	defer view.SetMetadataWorkLimitForTesting(before + (1 << 20))()
	event := domain.DomainEvent{Type: "team.deleted", AggregateID: src.Team.ID}
	_, err := view.persistTeamMetadata(t.Context(), nil, ws, f.data, &event, nil, false, false,
		func(*sqlTx) error { return errors.New("unexpected prepare") }, nil)
	if !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("purge over budget: %v", err)
	}
	if after := view.MetadataWorkUsedForTesting(); after != before {
		t.Fatalf("work after refusal = %d, was %d", after, before)
	}
}
