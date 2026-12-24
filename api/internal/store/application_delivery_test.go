package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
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
			if err := repo.FinishApplicationDelivery(ctx, second, true); err != nil {
				t.Fatal(err)
			}
			if current, err := repo.storedAgentTask(ctx, task.WorkspaceKey, task.ID); err != nil || current.DeliveredAt == nil || current.lease != "" {
				t.Fatalf("delivery %v, lease %q (%v)", current.DeliveredAt, current.lease, err)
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
	if err := repo.FinishApplicationDelivery(ctx, delivered, true); err != nil {
		t.Fatal(err)
	}
	if current, err := repo.storedAgentTask(ctx, task.WorkspaceKey, task.ID); err != nil || current.DeliveredAt == nil || current.lease != "" {
		t.Fatalf("delivery %v, lease %q (%v)", current.DeliveredAt, current.lease, err)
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

func TestApplicationDeliveryConcurrentSession(t *testing.T) {
	config := preparationDatabase(t)
	repo := openPreparationDatabase(t, config)
	peer := openPreparationDatabase(t, config)
	defer peer.Close()
	defer repo.Close()
	ctx := t.Context()
	for _, which := range []string{"delivered", "rescheduled", "fourth", "activity", "acknowledged", "deleted"} {
		t.Run(which, func(t *testing.T) {
			task := domain.AgentTask{ID: "mention_" + which, WorkspaceKey: "test-workspace", IssueID: "issue_1", AppUserID: "app", Version: 1}
			if err := repo.CreateMentionTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			claim := func() {
				t.Helper()
				if ok, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !ok {
					t.Fatalf("claim: %t (%v)", ok, err)
				}
			}
			appendActivity := func(a domain.AgentActivity) {
				t.Helper()
				next, err := repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, task.Version, a)
				if err != nil {
					t.Fatal(err)
				}
				task = next
			}
			if which == "deleted" {
				appendActivity(domain.AgentActivity{Type: "response", ActorID: "app", Body: "Earlier reply"})
				appendActivity(domain.AgentActivity{Type: "prompt", Body: "Continue"})
			}
			if which == "fourth" || which == "acknowledged" || which == "deleted" {
				for range 3 {
					claim()
					if err := repo.FinishApplicationDelivery(ctx, task, false); err != nil {
						t.Fatal(err)
					}
				}
			}
			claim()
			if which == "deleted" {
				before := task
				var due, after, lease string
				if err := repo.db.QueryRowContext(ctx, "SELECT next_attempt FROM application_agent_tasks WHERE id=?", task.ID).Scan(&due); err != nil {
					t.Fatal(err)
				}
				appendActivity(domain.AgentActivity{Type: "deleted", ActorID: "person", Metadata: map[string]any{"activityId": "00000000000000000002"}})
				if err := repo.db.QueryRowContext(ctx, "SELECT next_attempt,lease_until FROM application_agent_tasks WHERE id=?", task.ID).Scan(&after, &lease); err != nil || due == "" || due != after || lease != before.DeliveryLease {
					t.Fatalf("schedule %q -> %q, lease %q (%v)", due, after, lease, err)
				}
				if err := repo.FinishApplicationDelivery(ctx, before, false); err != nil {
					t.Fatal(err)
				}
				if got, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID); err != nil || got.Status != "error" {
					t.Fatalf("fourth send: %s (%v)", got.Status, err)
				}
				return
			}
			// Commit a session edit after the delivery read, before its write.
			edited := false
			edit := func() {
				edited = true
				_, err := peer.UpdateAgentTaskSession(ctx, task.WorkspaceKey, task.ID, func(current *domain.AgentTask) error {
					at := time.Now().UTC()
					current.LastActivityAt = &at
					if which == "rescheduled" {
						// An activity timestamp alone does not acknowledge a delivery.
						current.InitialPrompt = "Keep"
					} else {
						current.Plan = []domain.AgentPlanStep{{Content: "Keep", Status: "pending"}}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if which == "acknowledged" {
				edit()
			}
			race := WithSQLStatementObserver(ctx, func(query string) {
				if !edited && strings.HasPrefix(query, "UPDATE application_agent_tasks SET") {
					edit()
				}
			})
			var err error
			switch which {
			case "delivered":
				err = repo.MarkAgentTaskDelivered(race, task, time.Now())
			case "activity":
				_, err = repo.AppendAgentActivity(race, task.WorkspaceKey, task.ID, task.Version, domain.AgentActivity{Type: "response", Body: "Done"})
			default:
				err = repo.FinishApplicationDelivery(race, task, false)
			}
			if err != nil || !edited {
				t.Fatalf("edit %t, delivery %v", edited, err)
			}
			got, err := repo.storedAgentTask(ctx, task.WorkspaceKey, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if which == "rescheduled" {
				if got.InitialPrompt != "Keep" || got.FailedSends != 1 {
					t.Fatalf("prompt %q, failures %d", got.InitialPrompt, got.FailedSends)
				}
			} else if len(got.Plan) != 1 || got.Plan[0].Content != "Keep" || got.Status == "error" || which == "delivered" && got.DeliveredAt == nil || which == "activity" && got.Status != "complete" {
				t.Fatalf("plan %v, status %s, delivered %v", got.Plan, got.Status, got.DeliveredAt)
			}
		})
	}
}

// Compare the two orders over the same backlog, including jobs still leased.
func TestApplicationDeliveryDuePlan(t *testing.T) {
	repo := openPreparationDatabase(t, preparationDatabase(t))
	defer repo.Close()
	ctx := t.Context()
	for base := 0; base < 10000; base += 100 {
		var values []string
		var args []any
		for i := base; i < base+100; i++ {
			id, status, lease := fmt.Sprintf("mention_%05d", i), "pending", ""
			if i%3 == 1 {
				status, lease = "active", agentSessionNeverDue
			}
			raw, err := json.Marshal(domain.AgentTask{ID: id, Prompt: strings.Repeat("x", 512)})
			if err != nil {
				t.Fatal(err)
			}
			values = append(values, "(?,'test-workspace','issue','app',?,1,?,?,?)")
			args = append(args, id, status, raw, lease, formatStoredTime(time.Unix(int64(10000-i), 0)))
		}
		if _, err := repo.db.ExecContext(ctx, "INSERT INTO application_agent_tasks(id,workspace_key,issue_id,app_user_id,status,version,data,lease_until,next_attempt) VALUES "+strings.Join(values, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	var current string
	observe := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM application_agent_tasks") {
			current = query
		}
	})
	due, err := repo.PendingApplicationTasks(observe)
	if err != nil || len(due) != 16 || due[0].ID != "mention_09999" || current == "" {
		t.Fatalf("due order: %d rows (%v)", len(due), err)
	}
	old := "SELECT " + agentTaskColumns + " FROM application_agent_tasks WHERE status IN ('pending','active') AND archived_at='' AND next_attempt<=? AND lease_until<=? ORDER BY id LIMIT 16"
	now := formatStoredTime(time.Now())
	queries := []struct{ name, query string }{{"main", old}, {"branch", current}}
	t.Run("backlog", func(t *testing.T) {
		measureApplicationDue(t, repo, queries, now, 5)
	})
	t.Run("sparse", func(t *testing.T) {
		// One pending task per hundred IDs, with the oldest due time last by ID.
		if _, err := repo.db.ExecContext(ctx, "UPDATE application_agent_tasks SET lease_until='',status='pending',next_attempt=CASE WHEN id LIKE '%99' THEN next_attempt ELSE ? END", agentSessionNeverDue); err != nil {
			t.Fatal(err)
		}
		var total, ready int
		if err := repo.db.QueryRowContext(ctx, "SELECT COUNT(*),SUM(CASE WHEN next_attempt<=? THEN 1 ELSE 0 END) FROM application_agent_tasks", now).Scan(&total, &ready); err != nil || total != 10000 || ready != 100 {
			t.Fatalf("total %d, due %d (%v)", total, ready, err)
		}
		measureApplicationDue(t, repo, queries, now, 100)
	})
}

func measureApplicationDue(t *testing.T, repo *SQLiteStore, queries []struct{ name, query string }, now string, rounds int) {
	ctx := t.Context()
	for _, q := range queries {
		t.Logf("%s %s", q.name, q.query)
		if repo.dialect != "sqlite" {
			rows, err := repo.db.QueryContext(ctx, "EXPLAIN ANALYZE "+q.query, now, now)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatal(err)
				}
				t.Logf("%s %s", q.name, line)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
		}
	}
	type sample struct{ elapsed, wait []time.Duration }
	var results [2]sample
	for i := range rounds {
		for j := range queries {
			index := (i + j) % 2
			q := queries[index]
			pool := repo.db.queryPool(ctx, q.query)
			before := pool.Stats().WaitDuration
			start := time.Now()
			rows, err := repo.db.QueryContext(ctx, q.query, now, now)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for rows.Next() {
				if _, err := scanAgentTask(rows.Scan); err != nil {
					t.Fatal(err)
				}
				count++
			}
			if err := rows.Err(); err != nil || count != 16 {
				t.Fatalf("rows %d (%v)", count, err)
			}
			rows.Close()
			r := &results[index]
			r.elapsed = append(r.elapsed, time.Since(start))
			r.wait = append(r.wait, pool.Stats().WaitDuration-before)
		}
	}
	for i, r := range results {
		slices.Sort(r.elapsed)
		slices.Sort(r.wait)
		p50, p95 := (rounds*50-1)/100, (rounds*95-1)/100
		t.Logf("%s %d SELECTs including scan p50=%s p95=%s pool wait p50=%s p95=%s", queries[i].name, rounds, r.elapsed[p50], r.elapsed[p95], r.wait[p50], r.wait[p95])
	}
}

func TestApplicationDeliveryTurn(t *testing.T) {
	repo := openPreparationDatabase(t, preparationDatabase(t))
	defer repo.Close()
	ctx := t.Context()
	for _, name := range []string{"before first send", "between prompts", "before send", "during send", "after failure", "canceled"} {
		t.Run(name, func(t *testing.T) {
			task := domain.AgentTask{ID: "mention_" + strings.ReplaceAll(name, " ", "_"), WorkspaceKey: "test-workspace", IssueID: "issue_1", AppUserID: "app", Version: 1}
			if err := repo.CreateMentionTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			add := func(activity domain.AgentActivity) {
				t.Helper()
				next, err := repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, task.Version, activity)
				if err != nil {
					t.Fatal(err)
				}
				task = next
			}
			claim := func() {
				t.Helper()
				if ok, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			var at time.Time
			patch := func() {
				t.Helper()
				at = time.Now().UTC()
				updated, err := repo.UpdateAgentTaskSession(ctx, task.WorkspaceKey, task.ID, func(current *domain.AgentTask) error {
					if name == "during send" {
						current.ExternalURLs = []domain.AgentExternalURL{{URL: "https://agent.example/run"}}
					} else {
						current.Plan = []domain.AgentPlanStep{{Content: "Plan", Status: "pending"}}
					}
					current.LastActivityAt = &at
					return nil
				})
				if err != nil || updated.LastActivityAt == nil || !updated.LastActivityAt.Equal(at) {
					t.Fatalf("updated activity %v, want %v (%v)", updated.LastActivityAt, at, err)
				}
			}
			if name != "before first send" {
				add(domain.AgentActivity{Type: "response", ActorID: "app", Body: "Done"})
				if name == "between prompts" {
					patch()
				}
				add(domain.AgentActivity{Type: "prompt", Body: "Continue"})
				if task.StaleAt() != nil {
					t.Error("follow-up kept previous deadline")
				}
			}
			if name == "before first send" || name == "before send" {
				patch()
			}
			claim()
			if name == "during send" {
				patch()
			}
			if name == "canceled" {
				before := task
				add(domain.AgentActivity{Type: "deleted", ActorID: "person", Metadata: map[string]any{"activityId": "00000000000000000002"}})
				// The cancellation used by uninstall and by removing a delegation, including older servers.
				if _, err := repo.db.ExecContext(ctx, "UPDATE application_agent_tasks SET status='canceled',version=version+1 WHERE id=?", task.ID); err != nil {
					t.Fatal(err)
				}
				updates := 0
				repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
					if e.Type == "agent_task.updated" {
						updates++
					}
				})
				defer repo.SetRealtimeSink(nil)
				if err := repo.MarkAgentTaskDelivered(ctx, before, time.Now()); !errors.Is(err, ErrIssueVersion) {
					t.Errorf("mark: %v", err)
				}
				if err := repo.DeferApplicationDelivery(ctx, before, time.Minute); !errors.Is(err, ErrIssueVersion) {
					t.Errorf("defer: %v", err)
				}
				got, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID)
				if err != nil || got.DeliveredAt != nil || updates != 0 {
					t.Errorf("delivered %v, updates %d (%v)", got.DeliveredAt, updates, err)
				}
				return
			}
			if err := repo.FinishApplicationDelivery(ctx, task, false); err != nil {
				t.Fatal(err)
			}
			if name == "after failure" {
				patch()
			}
			got, err := repo.storedAgentTask(ctx, task.WorkspaceKey, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			var due string
			if err := repo.db.QueryRowContext(ctx, "SELECT next_attempt FROM application_agent_tasks WHERE id=?", task.ID).Scan(&due); err != nil {
				t.Fatal(err)
			}
			parked := due >= formatStoredTime(time.Now().Add(24*time.Hour))
			wantAck := name == "during send" || name == "after failure"
			wantFailures := uint8(1)
			if wantAck {
				wantFailures = 0
			}
			if parked != wantAck || got.Acknowledged != wantAck || got.FailedSends != wantFailures {
				t.Errorf("due %q, acknowledged %t, failures %d", due, got.Acknowledged, got.FailedSends)
			}
			if name == "during send" && len(got.ExternalURLs) != 1 || name != "during send" && len(got.Plan) != 1 {
				t.Error("session edit lost")
			}
			if name == "between prompts" {
				if got.LastActivityAt != nil || got.StaleAt() != nil {
					t.Error("the new prompt inherited activity from the last turn")
				}
			} else if got.LastActivityAt == nil || !got.LastActivityAt.Equal(at) || got.StaleAt() == nil || !got.StaleAt().Equal(at.Add(domain.AgentStaleAfter)) {
				t.Errorf("activity %v, stale at %v", got.LastActivityAt, got.StaleAt())
			}
		})
	}
}
