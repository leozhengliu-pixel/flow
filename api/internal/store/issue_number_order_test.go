package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueCreationFamilyBeforeNumber(t *testing.T) {
	p := newIssueCreateFixture(t)
	n, err := p.create(p.bind(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	parent := fmt.Sprintf("issue_%d", n)
	p.input.ParentID = &parent
	family, number := false, false
	ctx := WithSQLStatementObserver(ContextWithActor(t.Context(), p.data.Viewer), func(q string) {
		if strings.Contains(q, "FROM issue_records") && strings.Contains(q, "parent_id") {
			family = true
		}
		if strings.Contains(q, "SELECT last_number FROM issue_number_sequences") {
			number = true
			if !family {
				t.Error("number before family")
			}
		}
	})
	stop := errors.New("family checked")
	_, err = p.create(ctx, func(data *domain.Bootstrap) error {
		for _, row := range data.Issues {
			if row.ID == parent {
				return stop
			}
		}
		return errors.New("parent missing")
	})
	if !errors.Is(err, stop) || !number {
		t.Fatalf("number %v, error %v", number, err)
	}
}

func TestRecurringFamilySelectionBeforeNumber(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	ws := f.data.Workspace.URLKey
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "issue_number_sequences") {
			t.Error("number locked during selection")
		}
	})
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	profile := recurringOccurrenceImageProfile{sourceID: src.ID, scope: MutationScope{Expand: func([]domain.Issue) MutationScope {
		return MutationScope{IssueColumns: []IssueColumnScope{{Column: "parent_id", Values: []string{src.ID}}}}
	}}}
	ids, err := profile.issueFamily(ctx, tx, ws, owner, nil, nil, MutationScope{}, []string{src.ID})
	if err != nil || len(ids) != 1 || ids[0] != src.ID {
		t.Fatalf("family %v, error %v", ids, err)
	}
}
