package store

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueLifecycleSQLRulePages(t *testing.T) {
	p := newIssueCreateFixture(t)
	ws, team := p.data.Workspace.URLKey, p.input.TeamID
	const last = "rule-599"
	for start := 0; start < 600; start += 100 {
		tx, err := p.store.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for i := start; i < start+100; i++ {
			id := fmt.Sprintf("rule-%03d", i)
			active := id == last
			journalScalePut(t, tx, ws, "labelGroups", id, domain.LabelGroup{ID: id, Name: id, Scope: team})
			journalScalePut(t, tx, ws, "slaRules", id, domain.SLARule{ID: id, Enabled: active, TeamIDs: []string{team}})
			journalScalePut(t, tx, ws, "workflowDefinitions", id, domain.WorkflowDefinition{ID: id, Enabled: active, Trigger: "issueCreated", TeamID: team})
			journalScalePut(t, tx, ws, "triageRoutingRules", id, domain.TriageRoutingRule{ID: id, Enabled: active, TeamID: team, ResponsibilityID: id})
			journalScalePut(t, tx, ws, "triageResponsibilities", id, domain.TriageResponsibility{ID: id, Enabled: active, TeamID: team})
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	hasSLA := func(data *domain.Bootstrap) bool {
		return slices.ContainsFunc(data.SLARules, func(rule domain.SLARule) bool { return rule.ID == last })
	}
	var id string
	_, err := p.create(p.lifecycle(t, "issue.created"), func(data *domain.Bootstrap) error {
		if !hasSLA(data) ||
			!slices.ContainsFunc(data.WorkflowDefinitions, func(w domain.WorkflowDefinition) bool { return w.ID == last }) ||
			!slices.ContainsFunc(data.TriageRoutingRules, func(r domain.TriageRoutingRule) bool { return r.ID == last }) ||
			!slices.ContainsFunc(data.TriageResponsibilities, func(r domain.TriageResponsibility) bool { return r.ID == last }) {
			return errors.New("create omitted rules on the last page")
		}
		id = data.Issues[0].ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	priority := 2
	input := domain.BatchIssueUpdateInput{IssueIDs: []string{id}, Update: domain.IssueUpdateInput{Priority: &priority}}
	ctx := WithMetadataOutputOwner(p.lifecycle(t, "issue.batch_updated"), func(close func()) bool { t.Cleanup(close); return true })
	ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, id), input.Update)
	if err := p.store.MutateWorkspace(ctx, ws, "issue.batch_updated", "batch", input, func(data *domain.Bootstrap) error {
		if !hasSLA(data) {
			return errors.New("batch omitted SLA rule on the last page")
		}
		data.Issues[0].Priority = priority
		data.Issues[0].Version++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
