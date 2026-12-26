package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The due scheduler at a weekday 10:00 UTC and at a Sunday 10:00 UTC: exact
// due boundaries, cron weekday rules, disabled/manual/duplicate definitions,
// missing and disabled retry targets, stale and superseded retries, and a
// failing scheduled run.
func TestWorkflowDueSchedulerWeekdayAndSunday(t *testing.T) {
	env := workflowCloseSetup(t)
	sunday := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	monday := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	if sunday.Weekday() != time.Sunday || monday.Weekday() != time.Monday || !monday.Before(time.Now()) {
		t.Fatal("fixed tick clocks must be a past Sunday and Monday")
	}
	id := func(name string) string { return env.prefix + name }
	weekday, sundayRule, daily, late := id("weekday"), id("sunday"), id("daily-exact"), id("late")
	disabled, manual, duplicate, retryTarget := id("disabled"), id("manual-next"), id("duplicate"), id("retry-target")
	retryDisabled, failing := id("retry-disabled"), id("failing")
	schedules := []string{"0 10 * * 1-5", "0 10 * * 0", "@daily", "@hourly", "@weekly"}
	aggregates := []string{weekday, sundayRule, daily, late, disabled, manual, duplicate, retryTarget, retryDisabled, failing, id("missing")}
	for _, tick := range []struct {
		name   string
		now    time.Time
		cancel bool
		order  []string
	}{
		// Duplicate definition IDs persist as one record keyed by ID (the
		// later, due entry), so the scheduler runs it once.
		{"sunday-10:00Z", sunday, false, []string{sundayRule, daily, duplicate, failing, retryTarget, failing}},
		{"monday-10:00Z", monday, false, []string{weekday, sundayRule, daily, duplicate, failing, retryTarget, failing}},
		{"monday-canceled", monday, true, nil},
	} {
		t.Run(tick.name, func(t *testing.T) {
			now := tick.now
			seed := func(data *domain.Bootstrap) {
				at := func(value time.Time) *time.Time { return &value }
				definition := func(id, trigger, schedule string, enabled bool, next *time.Time, actions ...domain.WorkflowAction) domain.WorkflowDefinition {
					if len(actions) == 0 {
						actions = []domain.WorkflowAction{workflowCloseAction("notify")}
					}
					return domain.WorkflowDefinition{
						ID: id, Name: id, Trigger: trigger, Schedule: schedule, Enabled: enabled, NextRunAt: next,
						MaxAttempts: 8, CreatorID: env.viewer.ID, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock, Actions: actions,
					}
				}
				data.WorkflowDefinitions = []domain.WorkflowDefinition{
					definition(weekday, "schedule", "0 10 * * 1-5", true, at(monday)),
					definition(sundayRule, "schedule", "0 10 * * 0", true, at(sunday)),
					definition(daily, "schedule", "@daily", true, at(now)),
					definition(late, "schedule", "@hourly", true, at(now.Add(time.Nanosecond))),
					definition(disabled, "schedule", "@daily", false, at(now.Add(-time.Hour))),
					definition(manual, "manual", "", true, at(now.Add(-time.Hour))),
					definition(duplicate, "schedule", "@daily", true, at(now.Add(24*time.Hour))),
					definition(duplicate, "schedule", "@daily", true, at(now.Add(-time.Hour))),
					definition(retryTarget, "manual", "", true, nil,
						workflowCloseAction("setIssuePriority", "priority", "1"), workflowCloseAction("notify")),
					definition(retryDisabled, "manual", "", false, nil),
					definition(failing, "schedule", "@weekly", true, at(sunday.Add(-time.Hour)),
						workflowCloseAction("notify"), workflowCloseAction("assignIssue", "userId", "missing-user")),
				}
				data.WorkflowRuns = []domain.WorkflowRun{
					env.priorRun("retry-older", retryTarget, "failed", 1, at(now.Add(-time.Hour))),
					env.priorRun("retry-latest", retryTarget, "failed", 2, at(now)),
					env.priorRun("retry-disabled", retryDisabled, "failed", 1, at(now.Add(-time.Minute))),
					env.priorRun("retry-missing", id("missing"), "failed", 1, at(now.Add(-time.Minute))),
					env.priorRun("retry-not-due", weekday, "failed", 4, at(now.Add(time.Second))),
					env.priorRun("succeeded-with-retry", sundayRule, "succeeded", 1, at(now.Add(-time.Minute))),
					env.priorRun("retry-independent", failing, "failed", 2, at(now.Add(-time.Minute))),
				}
				// The latest attempt supersedes the older ticket for this same run.
				data.WorkflowRuns[1].Output["occurrenceId"] = data.WorkflowRuns[0].ID
			}
			var warm any
			for _, phase := range workflowClosePhases {
				t.Run(phase, func(t *testing.T) {
					env.reset(t, workflowCloseCase{}, seed)
					source := env.source(t, phase)
					service := &server{store: source}
					result := env.outcome(t, source, workflowCloseCall{aggregates: aggregates, schedules: schedules, unowned: true,
						wrap: func(ctx context.Context) context.Context {
							if !tick.cancel {
								return ctx
							}
							canceled, cancel := context.WithCancel(ctx)
							cancel()
							return canceled
						},
						run: func(ctx context.Context) (domain.WorkflowRun, error) {
							service.boundedWorkflowScheduleTick(ctx, now)
							return domain.WorkflowRun{}, nil
						}})
					var order []string
					for _, run := range result.newRuns {
						order = append(order, run.WorkflowID)
					}
					if !slices.Equal(order, tick.order) || result.events != len(tick.order) {
						t.Fatal("due scheduler changed which workflows ran or their order", order, result.events)
					}
					if tick.cancel && !result.unchanged {
						t.Fatal("canceled tick changed state")
					}
					for i, run := range result.newRuns {
						want := "succeeded"
						if run.WorkflowID == failing {
							want = "failed"
							if i == len(result.newRuns)-1 {
								if run.Trigger != "retry" || run.Output["occurrenceId"] != id("retry-independent") {
									t.Fatal("expected the older scheduled failure to retry separately", run)
								}
							} else if run.Trigger != "schedule" {
								t.Fatal("expected the regular scheduled run first", run)
							}
							if run.NextRetryAt == nil || run.Attempt != 3 {
								t.Fatal("failed scheduled run lost its retry history", run.Attempt, run.NextRetryAt)
							}
						}
						if run.Status != want || run.WorkflowID == retryTarget && (run.Trigger != "retry" || run.Attempt != 3 || run.Output["occurrenceId"] != id("retry-older")) {
							t.Fatal("scheduler run postimage changed", run)
						}
					}
					if phase == "warm" {
						warm = result.normalized
					} else if warm != nil && !reflect.DeepEqual(warm, result.normalized) {
						t.Fatal("scheduler rows, events or publication changed after reload")
					}
					t.Logf("tick=%s runs=%d SQL=%d", tick.name, len(result.newRuns), result.statements)
				})
			}
		})
	}
}

// Cancellation at every sampled SQL statement of a complete multi-action run
// leaves either the original rows or the complete committed rows, and
// never leaks bounded work.
func TestWorkflowRunCancellationAtomicity(t *testing.T) {
	env := workflowCloseSetup(t)
	test := workflowCloseCase{name: "cancel", trigger: "retry", issue: true, actions: allActions,
		seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
			data.WorkflowRuns = []domain.WorkflowRun{env.priorRun("prior", env.workflowID, "failed", 2, &env.past)}
		}}
	var warm any
	for _, phase := range workflowClosePhases {
		t.Run(phase, func(t *testing.T) {
			execute := func(t *testing.T, cancelAt int) workflowCloseResult {
				t.Helper()
				env.reset(t, test, nil)
				source := env.source(t, phase)
				service := &server{store: source}
				cancel, seen := context.CancelFunc(func() {}), 0
				return env.outcome(t, source, workflowCloseCall{aggregates: []string{env.workflowID},
					wrap: func(ctx context.Context) context.Context {
						ctx, cancel = context.WithCancel(ctx)
						t.Cleanup(cancel)
						return ctx
					},
					observe: func() {
						seen++
						if seen == cancelAt {
							cancel()
						}
					},
					run: func(ctx context.Context) (domain.WorkflowRun, error) {
						return service.runWorkflow(ctx, env.workspace, env.workflowID, "retry", "issue", env.issue.ID, false)
					}})
			}
			complete := execute(t, 0)
			if complete.err != nil || complete.run.Status != "succeeded" {
				t.Fatal("uncanceled run must succeed", complete.err, complete.run.Status)
			}
			if phase == "warm" {
				warm = complete.state
			} else if warm != nil && !reflect.DeepEqual(warm, complete.state) {
				t.Fatal("successful workflow run changed after reload")
			}
			total := complete.statements
			points := map[int]bool{}
			for _, point := range []int{1, 2, 3, 5, 8, total / 4, total / 2, 3 * total / 4, total - 2, total - 1, total} {
				if point >= 1 && point <= total {
					points[point] = true
				}
			}
			sorted := make([]int, 0, len(points))
			for point := range points {
				sorted = append(sorted, point)
			}
			slices.Sort(sorted)
			for _, point := range sorted {
				result := execute(t, point)
				switch {
				case result.unchanged && result.err != nil && result.published == 0:
				case !result.unchanged && reflect.DeepEqual(complete.state, result.state):
				default:
					t.Fatalf("cancellation at SQL statement %d/%d left a partial state (err=%v unchanged=%t published=%d)", point, total, result.err, result.unchanged, result.published)
				}
				t.Logf("cancel-at=%d/%d err=%v unchanged=%t", point, total, result.err, result.unchanged)
			}
		})
	}
}

// Each scheduler tick uses the installed workflow generation.
func TestWorkflowSchedulerDispatchGuard(t *testing.T) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "automation_intake.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	print := func(node ast.Node) string {
		var out strings.Builder
		if err := printer.Fprint(&out, set, node); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	functions := map[string]*ast.FuncDecl{}
	for _, declaration := range file.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok {
			functions[function.Name.Name] = function
		}
	}
	scheduler, runner := functions["startWorkflowScheduler"], functions["runWorkflow"]
	if scheduler == nil || runner == nil {
		t.Fatal("workflow scheduler or runner moved")
	}
	tickText := print(scheduler.Body)
	if strings.Count(tickText, "s.boundedWorkflowScheduleTick(ctx, time.Now().UTC())") != 1 || strings.Contains(tickText, "s.store.") {
		t.Fatal("scheduler must dispatch each tick to the installed workflow reader")
	}
	runText := print(runner.Body)
	const fallback = `s.store.MutateWorkflowRun(ctx, key, id, resourceType, resourceID, payload, mutate)`
	const scheduled = `s.store.TryScheduledNotify(ctx, key, item, mutate)`
	var dispatch *ast.IfStmt
	for _, stmt := range runner.Body.List {
		if branch, ok := stmt.(*ast.IfStmt); ok && strings.Contains(print(branch), scheduled) {
			dispatch = branch
		}
	}
	if dispatch == nil || dispatch.Init != nil || dispatch.Else != nil ||
		print(dispatch.Cond) != `dueOnly && trigger == "schedule" && resourceType == "" && resourceID == ""` ||
		len(dispatch.Body.List) != 2 || print(dispatch.Body.List[0]) != `item := store.WorkflowScheduleItem{WorkflowID: id, Trigger: trigger}` {
		t.Fatal("only due schedule callbacks without resources can use the reminder writer")
	}
	call, ok := dispatch.Body.List[1].(*ast.IfStmt)
	if !ok || call.Init == nil || print(call.Init) != "handled, err := "+scheduled || print(call.Cond) != "handled" ||
		call.Else != nil || len(call.Body.List) != 1 || print(call.Body.List[0]) != "return run, err" {
		t.Fatal("a handled reminder must return without executing the fallback")
	}
	if strings.Count(runText, fallback) != 1 || strings.Count(runText, scheduled) != 1 ||
		strings.Index(runText, scheduled) > strings.Index(runText, fallback) || strings.Count(runText, "s.store.") != 2 {
		t.Fatal("runWorkflow must dispatch the callback to the selected writer")
	}
}
