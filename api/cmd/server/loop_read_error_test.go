package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Remove the selected generation between lookup and retention, then install
// the same workspace from SQL for the next attempt.
func refuseLoopField(t *testing.T, repo *store.SQLiteStore, workspace, field string, attempt func()) {
	t.Helper()
	refused := false
	repo.SetSkeletalReadObserverForTesting(func(accessor string) {
		if !refused && accessor == "WorkspaceMetadataFields("+field+")" {
			refused = true
			if err := repo.WithdrawInstalledWorkspaceForTesting(workspace); err != nil {
				t.Fatal(err)
			}
		}
	})
	defer repo.SetSkeletalReadObserverForTesting(nil)
	attempt()
	if !refused {
		t.Fatal("did not reach", field)
	}
	if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
}

func TestLoopDocumentReadRecovery(t *testing.T) {
	db := newScaleDatabase(t)
	s := &server{store: db.repo}
	s.agent.WriteTools, s.agent.ToolsEnabled = true, true
	ctx := t.Context()
	doc := domain.Document{ID: "daily", Title: "Daily notes", Content: "First", Version: 1}
	save := func(t *testing.T) {
		t.Helper()
		if err := db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.notes", doc.ID, nil, func(data *domain.Bootstrap) error {
			data.Documents = []domain.Document{doc}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	save(t)
	contract := appendContract()
	rec := &loopRunRecorder{workspace: db.key, run: domain.LoopRun{ID: "first", LoopID: "daily-loop", Occurrence: "2026-12-23"}}
	other := &loopRunRecorder{workspace: db.key, run: rec.run}
	other.run.ID = "second"
	replace := domain.AgentToolCall{Name: "save_document", Arguments: json.RawMessage(`{"id":"daily","content":"Replacement"}`)}
	scope := &loopScope{s: s, workspace: db.key}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := scope.check(cancelled, replace); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled document check: %v", err)
	}
	if err := scope.check(ctx, replace); err != nil {
		t.Fatal(err)
	}
	remove := domain.AgentToolCall{Name: "delete_document", Arguments: replace.Arguments}
	if _, err := s.loopContractCallRefusal(cancelled, rec, domain.Bootstrap{}, contract, remove); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled contract check: %v", err)
	}
	if _, err := s.loopContractCallRefusal(ctx, rec, domain.Bootstrap{}, contract, remove); err != nil {
		t.Fatal(err)
	}
	refuseLoopField(t, db.repo, db.key, "documents", func() {
		if _, err := s.prepareLoopDocumentWrite(t.Context(), rec, domain.Bootstrap{}, contract, replace); !errors.Is(err, store.ErrBoundedMetadataCoverage) {
			t.Errorf("save with unreadable document: %v", err)
		}
	})
	if _, err := s.prepareLoopDocumentWrite(t.Context(), rec, domain.Bootstrap{}, contract, replace); err == nil || !strings.Contains(err.Error(), "existing content") {
		t.Fatalf("replacement after recovery: %v", err)
	}
	for _, outcome := range []string{"completed", "error"} {
		t.Run(outcome, func(t *testing.T) {
			entry := "\n" + outcome
			rec.run.Occurrence = outcome
			other.run.Occurrence = rec.run.Occurrence
			call := domain.AgentToolCall{Name: "save_document", Arguments: json.RawMessage(strings.TrimPrefix(loopAppendCall(doc.ID, entry), "tool:save_document "))}
			write, err := s.prepareLoopDocumentWrite(t.Context(), rec, domain.Bootstrap{}, contract, call)
			if err != nil || write.claim == nil {
				t.Fatalf("first append: %+v %v", write, err)
			}
			doc.Content += entry
			doc.Version++
			save(t)
			refuseLoopField(t, db.repo, db.key, "documents", func() {
				if outcome == "completed" {
					s.verifyLoopDocumentWrite(db.key, write, nil)
					s.settleLoopDocumentClaim(db.key, write, nil)
				} else {
					s.settleLoopDocumentClaim(db.key, write, store.ErrCommitOutcomeUnknown)
				}
			})
			check := func(status string) {
				t.Helper()
				claim, err := db.repo.LoopDocumentAppend(ctx, db.key, rec.run.LoopID, rec.run.Occurrence, doc.ID)
				if err != nil || claim.Status != status || claim.RunID != rec.run.ID {
					t.Fatalf("expected %s claim, got %+v %v", status, claim, err)
				}
			}
			check(store.LoopAppendPending)
			if retry, err := s.prepareLoopDocumentWrite(t.Context(), other, domain.Bootstrap{}, contract, call); err == nil || retry.record.ExistingRunID != rec.run.ID {
				t.Fatalf("second run: %+v %v", retry, err)
			}
			check(store.LoopAppendAppended)
			rec.run.ToolCalls = []domain.LoopRunToolCall{{Document: write.record, Status: outcome}}
			if retry, err := s.prepareLoopDocumentWrite(t.Context(), rec, domain.Bootstrap{}, contract, call); err != nil || retry.applied == "" {
				t.Fatalf("same run: %+v %v", retry, err)
			}
			if got, err := mcpFindDocument(db.bootstrap(t), doc.ID); err != nil || got.Content != doc.Content || strings.Count(got.Content, entry) != 1 {
				t.Fatalf("stored content %q: %v", got.Content, err)
			}
		})
	}
}

func TestLoopAppendOwnerReadRecovery(t *testing.T) {
	db := newScaleDatabase(t)
	s := &server{store: db.repo}
	ctx := t.Context()
	run := domain.LoopRun{ID: "owner", LoopID: "log", Occurrence: "2026-12-23", Status: "running", StartedAt: time.Now().UTC()}
	if err := db.repo.CreateLoopRun(ctx, db.key, run, store.LoopRunLease{}); err != nil {
		t.Fatal(err)
	}
	doc := domain.Document{ID: "notes", Version: 1}
	claim := func(id string) (*loopDocumentWrite, error) {
		rec := &loopRunRecorder{workspace: db.key, run: run}
		rec.run.ID = id
		write := &loopDocumentWrite{record: &domain.LoopRunDocumentWrite{Key: loopDocumentAppendKey(doc.ID, "entry")}}
		return write, s.claimLoopOccurrenceAppend(rec, write, doc, "entry", loopOpAppend)
	}
	if first, err := claim(run.ID); err != nil || first.claim == nil {
		t.Fatal("first claim", err)
	}
	const update = "UPDATE loop_run_records SET data=? WHERE workspace_key=? AND id=?"
	metadataReloadSourceExec(t, db, update, []byte("{"), db.key, run.ID)
	if retry, err := claim("other"); err == nil || retry.claim != nil || retry.record.ExistingRunID != "" {
		t.Fatalf("unreadable owner: %+v %v", retry, err)
	}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	metadataReloadSourceExec(t, db, update, raw, db.key, run.ID)
	if retry, err := claim("other"); err == nil || retry.record.ExistingRunID != run.ID {
		t.Fatalf("live owner: %+v %v", retry, err)
	}
	if _, err := db.repo.UpdateLoopRun(ctx, db.key, run.ID, nil, func(item *domain.LoopRun) error {
		item.Status = "interrupted"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if retry, err := claim("other"); err != nil || retry.claim == nil || retry.claim.RunID != "other" {
		t.Fatalf("takeover: %+v %v", retry, err)
	}
	if retry, err := claim("other"); err != nil || retry.claim != nil {
		t.Fatalf("second takeover: %+v %v", retry, err)
	}
	if retry, err := claim("next"); err != nil || retry.claim == nil {
		t.Fatalf("missing owner: %+v %v", retry, err)
	}
}

func TestLoopExternalSyncReadRecovery(t *testing.T) {
	f := newEventLoopFixture(t, false)
	s := f.service
	s.agent.WriteTools, s.agent.ToolsEnabled = true, true
	editEventLoops(t, f, func(data *domain.Bootstrap) {
		data.Asks = append(data.Asks, domain.Ask{ID: "intake", IssueID: "scope-issue", Source: "email"})
	})
	installEventLoops(t, f)
	scope := &loopScope{s: s, workspace: f.workspace, teams: map[string]bool{"scope-public": true}}
	check := func(ctx context.Context, ref string) error {
		args, _ := json.Marshal(map[string]string{"id": ref, "title": "Update"})
		return scope.check(ctx, domain.AgentToolCall{Name: "save_issue", Arguments: args})
	}
	for _, ref := range []string{"scope-issue", "missing"} {
		ctx, cancel := context.WithCancel(t.Context())
		attempt := store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
			if strings.Contains(query, " FROM issue_records ") && len(args) >= 2 && (args[1] == "scope-issue" || args[1] == "MISSING") {
				cancel()
			}
		})
		err := check(attempt, ref)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled lookup %s: %v", ref, err)
		}
		if err := check(t.Context(), ref); ref == "missing" && err != nil || ref == "scope-issue" && (err == nil || !strings.Contains(err.Error(), "externally synced")) {
			t.Fatalf("recovered lookup %s: %v", ref, err)
		}
	}
	if err := check(t.Context(), "scp-1"); err == nil || !strings.Contains(err.Error(), "externally synced") {
		t.Fatalf("synced issue by identifier: %v", err)
	}
	refuseLoopField(t, f.reader, f.workspace, "asks", func() {
		if err := check(t.Context(), "scope-issue"); !errors.Is(err, store.ErrBoundedMetadataCoverage) {
			t.Fatalf("unreadable intake: %v", err)
		}
	})
	if err := check(t.Context(), "scope-issue"); err == nil || !strings.Contains(err.Error(), "externally synced") {
		t.Fatalf("recovered intake: %v", err)
	}
	if err := check(t.Context(), "scope-child"); err != nil {
		t.Fatal(err)
	}
	if err := check(t.Context(), "absent"); err != nil {
		t.Fatalf("missing issue should reach the tool: %v", err)
	}
}

func TestLoopEventIssueReadRecovery(t *testing.T) {
	id := idgen.New("loop-")
	f := newEventLoopFixture(t, false, id)
	editEventLoops(t, f, func(data *domain.Bootstrap) {
		loopByID(data, id).TriggerType = "issue"
	})
	installEventLoops(t, f)
	e := &routedEvent{workspace: f.workspace, step: 3, event: domain.DomainEvent{
		ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: "scope-issue", CreatedAt: time.Now().UTC(),
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempt := store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, " FROM issue_records ") && calledFrom(".IssueRecord") {
			cancel()
		}
	})
	if err := f.service.routeEvent(attempt, e, false); !errors.Is(err, store.ErrEventReceiversUnavailable) || !errors.Is(err, context.Canceled) || e.step != 3 || f.runs(t, id) != 0 {
		t.Fatalf("refused read: step=%d err=%v", e.step, err)
	}
	for range 2 {
		if err := f.service.routeEvent(t.Context(), e, false); err != nil || e.failed != nil || e.step != 4 || f.runs(t, id) != 1 {
			t.Fatalf("recovered: step=%d err=%v failed=%v", e.step, err, e.failed)
		}
	}
	e.step, e.event.AggregateID = 3, "absent"
	if err := f.service.routeEvent(t.Context(), e, false); err != nil || e.failed != nil || e.step != 4 || f.runs(t, id) != 1 {
		t.Fatalf("missing issue: step=%d err=%v failed=%v", e.step, err, e.failed)
	}
}

func TestLoopContractReadRecovery(t *testing.T) {
	db := newScaleDatabase(t)
	s := &server{store: db.repo, authDisabled: true}
	s.loopRunLimits.Store(testLoopLimits())
	loop := domain.Loop{ID: "report", OwnerID: db.bootstrap(t).Viewer.ID, OutputContract: appendContract()}
	loop.OutputContract.Source = loopContractPerson
	loop.OutputContract.Outputs[0].Target.Title = "Weekly notes"
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.notes", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = []domain.Document{{ID: "weekly", Title: "Weekly notes", Creator: data.Viewer}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rec := &loopRunRecorder{workspace: db.key}
	prepare := func() error {
		ctx := t.Context()
		_, err := s.prepareLoopRun(ctx, db.key, loop, loopTrigger{}, rec, s.inProcessLoopConnectors(ctx, db.key, loop, rec))
		return err
	}
	for _, field := range []string{"users", "documents"} {
		refuseLoopField(t, db.repo, db.key, field, func() {
			if err := prepare(); !errors.Is(err, store.ErrBoundedMetadataCoverage) || rec.run.OutputContract != nil {
				t.Errorf("%s: contract=%+v err=%v", field, rec.run.OutputContract, err)
			}
		})
	}
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	first := rec.run.OutputContract
	if first == nil || first.Outputs[0].Target.DocumentID != "weekly" {
		t.Fatalf("recovered contract: %+v", first)
	}
	if err := prepare(); err != nil || rec.run.OutputContract != first {
		t.Fatalf("contract not reused: %v", err)
	}
}

func TestLoopScheduleReadRecovery(t *testing.T) {
	for _, refusal := range []string{"budget", "generation", "previous run"} {
		t.Run(refusal, func(t *testing.T) {
			db := newScaleDatabase(t)
			s := newEventLoopServer(db.repo)
			cleanupTestServer(t, s)
			id := idgen.New("daily-")
			due := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.schedule", "", nil, func(data *domain.Bootstrap) error {
				data.Loops = []domain.Loop{{ID: id, OwnerID: data.Viewer.ID, Creator: data.Viewer, Name: "Daily", Level: "workspace",
					Instructions: "Summarize changes.", Status: "published", Enabled: true, TriggerType: "schedule",
					CreatedAt: due.AddDate(0, 0, -1), NextRunAt: &due, TriggerConfig: map[string]any{"unit": "day", "time": "10:00"}}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var recoverRead func()
			if refusal != "previous run" {
				db.repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
					if event.Type != "loop.scheduled" || recoverRead != nil {
						return
					}
					if refusal == "budget" {
						recoverRead = db.repo.SetMetadataWorkLimitForTesting(1)
						return
					}
					if err := db.repo.WithdrawInstalledWorkspaceForTesting(db.key); err != nil {
						t.Fatal(err)
					}
					recoverRead = func() {
						if err := db.repo.ReloadWorkspaceFromSQLForTesting(t.Context(), db.key); err != nil {
							t.Fatal(err)
						}
					}
				})
			} else {
				run := domain.LoopRun{ID: "previous", LoopID: id, Status: "completed", StartedAt: due.Add(-time.Hour)}
				if err := db.repo.CreateLoopRun(t.Context(), db.key, run, store.LoopRunLease{}); err != nil {
					t.Fatal(err)
				}
				const update = "UPDATE loop_run_records SET data=? WHERE workspace_key=? AND id=?"
				metadataReloadSourceExec(t, db, update, []byte("{"), db.key, run.ID)
				loopGuards.finishing(id+"|", run.ID)
				defer loopGuards.releaseRun(id+"|", run.ID)
				recoverRead = func() { metadataReloadSourceExec(t, db, update, []byte(`{"id":"previous"}`), db.key, run.ID) }
			}
			// Drive the existing deferred start queue synchronously.
			q := &s.waitingEvents.starts
			q.running = true
			tick := due.Add(time.Second)
			s.runDueLoops(db.key, tick)
			if recoverRead == nil {
				t.Fatal("schedule was not stamped")
			}
			if refusal == "previous run" && len(q.events) == 1 {
				if err := s.routeLoopStart(t.Context(), q.events[0], false); !errors.Is(err, store.ErrEventReceiversUnavailable) {
					t.Fatalf("second failed read must request backoff: %v", err)
				}
			}
			recoverRead()
			if len(q.events) != 1 || !q.events[0].start.trigger.ScheduledAt.Equal(due) {
				t.Fatalf("expected one deferred occurrence, got %d", len(q.events))
			}
			s.routeWaitingStarts(t.Context())
			s.runDueLoops(db.key, tick)
			runs, err := db.repo.ListLoopRuns(t.Context(), db.key, id, 10)
			want := 1
			if refusal == "previous run" {
				want++
			}
			if err != nil || len(runs) != want || runs[0].Trigger != "schedule" || runs[0].Occurrence != due.Format("2006-01-02") {
				t.Fatalf("recovered runs: %+v %v", runs, err)
			}
		})
	}
}

func TestLoopRunReadFailures(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	_, key, loop := workerToolLoopFixture(t, repo)
	ctx := context.WithValue(t.Context(), workspaceKeyContextKey{}, key)
	ctx = context.WithValue(ctx, authUserContextKey{}, domain.User{ID: loop.OwnerID})
	run := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "completed", StartedAt: time.Now().UTC()}
	personalCheck(t, repo.CreateLoopRun(ctx, key, run, store.LoopRunLease{}))
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, key)
	personalCheck(t, err)
	s := &server{store: view, authDisabled: true}
	for _, test := range []struct {
		name, method, path string
		handler            http.HandlerFunc
	}{
		{"viewer", "WorkspaceMetadataFieldsScoped", "/api/loops/" + loop.ID + "/runs/" + run.ID, s.getLoopRun},
		{"run", "LoopRun", "/api/loops/" + loop.ID + "/runs/" + run.ID, s.getLoopRun},
		{"list", "LoopRunCounts", "/api/loops", s.listLoops},
		{"loop", "LoopRunCounts", "/api/loops/" + loop.ID, s.getLoop},
	} {
		t.Run(test.name, func(t *testing.T) {
			get := func(ctx context.Context) *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(ctx, "GET", test.path, nil)
				r.SetPathValue("id", loop.ID)
				r.SetPathValue("runId", run.ID)
				w := httptest.NewRecorder()
				test.handler(w, r)
				return w
			}
			fault := failRoleRead(ctx, test.method)
			if w := get(fault); !fault.fired.Load() || w.Code != 503 || w.Header().Get("Retry-After") == "" {
				t.Fatalf("read failed=%v HTTP %d retry=%q", fault.fired.Load(), w.Code, w.Header().Get("Retry-After"))
			}
			want := run.ID
			if test.method == "LoopRunCounts" {
				want = `"runCount30d":1`
			}
			if w := get(ctx); w.Code != 200 || !strings.Contains(w.Body.String(), want) {
				t.Fatalf("retry HTTP %d, expected %q", w.Code, want)
			}
		})
	}

	cold, scope := store.WithColdScope(ctx, "GET /api/bootstrap")
	defer scope.Close()
	legacy, err := view.ColdRequestView(cold, key)
	personalCheck(t, err)
	if legacy.BoundedMetadataEnabled() {
		t.Fatal("expected a legacy bootstrap view")
	}
	for name, source := range map[string]*store.SQLiteStore{"bounded": view, "legacy": legacy} {
		service := &server{store: source, authDisabled: true}
		for path, handler := range map[string]http.HandlerFunc{"/api/bootstrap": service.bootstrap, "/api/issue-records/bootstrap": service.issueRecordsBootstrap} {
			t.Run(name+path, func(t *testing.T) {
				for _, want := range []int{0, 0, 1} {
					r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
					fault := failRoleRead(ctx, "LoopRunCounts")
					if want == 0 {
						r = r.WithContext(fault)
					}
					r, closeOutput := beginRequestResourceReads(r)
					w := httptest.NewRecorder()
					handler(w, r)
					closeOutput()
					if want == 0 && !fault.fired.Load() {
						t.Fatal("count read did not fire")
					}
					var data domain.Bootstrap
					if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || w.Code != http.StatusOK {
						t.Fatalf("bootstrap HTTP %d err=%v", w.Code, err)
					}
					if got := loopByID(&data, loop.ID); got == nil || got.RunCount30d != want {
						t.Fatalf("expected loop with count %d", want)
					}
				}
			})
		}
	}
}
