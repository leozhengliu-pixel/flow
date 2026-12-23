package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestApplicationDeliveryLeaseTakeover(t *testing.T) {
	for name, repo := range textLimitStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			id := fmt.Sprintf("mention_%d", time.Now().UnixNano())
			task := domain.AgentTask{ID: id, Version: 1, WorkspaceKey: "test-workspace", IssueID: "issue_1", AppUserID: "app"}
			if err := repo.CreateMentionTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			first, second := task, task
			if ok, err := repo.ClaimApplicationTask(ctx, &first); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if _, err := repo.db.ExecContext(ctx, "UPDATE application_agent_tasks SET lease_until='' WHERE id=?", id); err != nil {
				t.Fatal(err)
			}
			if ok, err := repo.ClaimApplicationTask(ctx, &second); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if err := repo.MarkAgentTaskDelivered(ctx, first, time.Now()); !errors.Is(err, ErrIssueVersion) {
				t.Errorf("superseded delivery stamp = %v", err)
			}
			if err := repo.FinishApplicationDelivery(ctx, first, false); !errors.Is(err, ErrIssueVersion) {
				t.Errorf("superseded completion = %v", err)
			}
			if ok, err := repo.ClaimApplicationTask(ctx, &task); err != nil || ok {
				t.Fatal("current lease", ok, err)
			}
			if err := repo.MarkAgentTaskDelivered(ctx, second, time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := repo.FinishApplicationDelivery(ctx, second, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
