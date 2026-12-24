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

func TestApplicationDeliveryFailedSends(t *testing.T) {
	repo := openPreparationDatabase(t, preparationDatabase(t))
	defer repo.Close()
	ctx := t.Context()
	task := domain.AgentTask{ID: "mention_send", Version: 1, WorkspaceKey: "test-workspace", IssueID: "issue_1", AppUserID: "app"}
	if err := repo.CreateMentionTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	update := func(set string) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, "UPDATE application_agent_tasks SET "+set+" WHERE id=?", task.ID); err != nil {
			t.Fatal(err)
		}
	}
	claim := func() domain.AgentTask {
		t.Helper()
		update("next_attempt=''")
		next, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := repo.ClaimApplicationTask(ctx, &next); err != nil || !ok {
			t.Fatalf("claim: %t (%v)", ok, err)
		}
		return next
	}
	fail := func(delay time.Duration) {
		t.Helper()
		current := claim()
		start := time.Now()
		if err := repo.FinishApplicationDelivery(ctx, current, false); err != nil {
			t.Fatal(err)
		}
		var status, due, lease string
		if err := repo.db.QueryRowContext(ctx, "SELECT status,next_attempt,lease_until FROM application_agent_tasks WHERE id=?", task.ID).Scan(&status, &due, &lease); err != nil {
			t.Fatal(err)
		}
		if status != "pending" || lease != "" || due < formatStoredTime(start.Add(delay)) || due > formatStoredTime(time.Now().Add(delay)) {
			t.Errorf("want pending in %s, got %s due %q lease %q", delay, status, due, lease)
		}
		if claimed, err := repo.ClaimDueApplicationTask(ctx, &current); err != nil || claimed {
			t.Fatalf("claim from a stale list during backoff: %t (%v)", claimed, err)
		}
	}

	update("attempts=500")
	fail(time.Minute)
	// An older worker claims the task and releases it without sending.
	update("attempts=attempts+1,lease_until='2020-01-01T00:00:00.000000000Z'")
	update("lease_until=''")
	fail(time.Hour)
	delivered := claim()
	if err := repo.MarkAgentTaskDelivered(ctx, delivered, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishApplicationDelivery(ctx, delivered, true); err != nil {
		t.Fatal(err)
	}
	fail(time.Minute)
	fail(time.Hour)
	fail(6 * time.Hour)
	old := claim()
	update("lease_until=''")
	current := claim()
	if err := repo.FinishApplicationDelivery(ctx, old, false); !errors.Is(err, ErrIssueVersion) {
		t.Fatalf("old lease: %v", err)
	}
	if err := repo.FinishApplicationDelivery(ctx, current, false); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishApplicationDelivery(ctx, current, false); !errors.Is(err, ErrIssueVersion) {
		t.Fatalf("repeat: %v", err)
	}
	activities, err := repo.AgentActivities(ctx, task.WorkspaceKey, task.ID, "")
	if err != nil || len(activities) != 1 || activities[0].Type != "error" || activities[0].Body == "" {
		t.Fatalf("expected one delivery error, got %+v (%v)", activities, err)
	}
	failed, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID)
	if err != nil || failed.Status != "error" {
		t.Fatalf("failed task: %s (%v)", failed.Status, err)
	}
	retried, err := repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, failed.Version, domain.AgentActivity{Type: "retry", ActorID: "person"})
	if err != nil || retried.Status != "pending" {
		t.Fatalf("retry: %s (%v)", retried.Status, err)
	}
	fail(time.Minute)
	late := claim()
	if _, err := repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, late.Version, domain.AgentActivity{Type: "prompt", Body: "New question", ActorID: "person"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishApplicationDelivery(ctx, late, false); !errors.Is(err, ErrIssueVersion) {
		t.Fatalf("old prompt: %v", err)
	}
	fail(time.Minute)
}

func TestApplicationDeliveryDueOrder(t *testing.T) {
	repo := openPreparationDatabase(t, preparationDatabase(t))
	defer repo.Close()
	ctx := t.Context()
	for i := range 17 {
		id := fmt.Sprintf("mention_%02d", i)
		if err := repo.CreateMentionTask(ctx, domain.AgentTask{ID: id, WorkspaceKey: "test-workspace", IssueID: "issue_1", AppUserID: "app"}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if _, err := repo.db.ExecContext(ctx, "UPDATE application_agent_tasks SET next_attempt=? WHERE id=?", formatStoredTime(time.Now().Add(-time.Minute)), id); err != nil {
				t.Fatal(err)
			}
		}
	}
	due, err := repo.PendingApplicationTasks(ctx)
	if err != nil || len(due) != 16 {
		t.Fatalf("due tasks: %d (%v)", len(due), err)
	}
	for i, task := range due {
		if want := fmt.Sprintf("mention_%02d", i+1); task.ID != want {
			t.Fatalf("position %d: %s, want %s", i, task.ID, want)
		}
	}
}

func TestApplicationDeliveryTextTask(t *testing.T) {
	repo := openPreparationDatabase(t, preparationDatabase(t))
	defer repo.Close()
	ctx := t.Context()
	task := domain.AgentTask{ID: "mention_text", WorkspaceKey: "test-workspace", IssueID: "issue_1", AppUserID: "app", Prompt: "Résumé 你好"}
	if err := repo.CreateMentionTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	asText := func() {
		t.Helper()
		var raw string
		if err := repo.db.QueryRowContext(ctx, "SELECT data FROM application_agent_tasks WHERE id=?", task.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		value := "?"
		if repo.dialect == "postgres" {
			value = "convert_to(?,'UTF8')"
		}
		if _, err := repo.db.ExecContext(ctx, "UPDATE application_agent_tasks SET data="+value+" WHERE id=?", raw, task.ID); err != nil {
			t.Fatal(err)
		}
		if repo.dialect == "sqlite" {
			var kind string
			if err := repo.db.QueryRowContext(ctx, "SELECT typeof(data) FROM application_agent_tasks WHERE id=?", task.ID).Scan(&kind); err != nil || kind != "text" {
				t.Fatalf("stored as %q (%v)", kind, err)
			}
		}
		if repo.dialect == "mysql" {
			var column, parameter string
			var equal bool
			if err := repo.db.QueryRowContext(ctx, "SELECT CHARSET(data),CHARSET(?),data=? FROM application_agent_tasks WHERE id=?", []byte(raw), []byte(raw), task.ID).Scan(&column, &parameter, &equal); err != nil || column != "binary" || parameter != "binary" || !equal {
				t.Fatalf("column %s parameter %s equal %t (%v)", column, parameter, equal, err)
			}
			t.Logf("column %s parameter %s", column, parameter)
		}
	}
	asText()
	if _, err := repo.UpdateAgentTaskSession(ctx, task.WorkspaceKey, task.ID, func(current *domain.AgentTask) error {
		current.Prompt += "!"
		return nil
	}); err != nil {
		t.Errorf("session update: %v", err)
	}
	for i, want := range []string{"pending", "pending", "pending", "error"} {
		asText()
		next, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := repo.ClaimApplicationTask(ctx, &next); !ok || err != nil {
			t.Fatalf("claim: %t (%v)", ok, err)
		}
		if err := repo.FinishApplicationDelivery(ctx, next, false); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
		current, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID)
		if err != nil || current.Status != want || current.Prompt != task.Prompt+"!" {
			t.Fatalf("attempt %d: status %s, prompt %q (%v)", i+1, current.Status, current.Prompt, err)
		}
	}
}
