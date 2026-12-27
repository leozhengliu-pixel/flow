package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueMoveRechecksAttachedDocuments(t *testing.T) {
	for _, mode := range []string{"single", "batch"} {
		t.Run(mode, func(t *testing.T) {
			f := newIssueRowCopyFixture(t, false)
			issue := f.seedIssue(t, "move-with-doc", 9451, nil)
			f.reloadView(t)
			update := domain.IssueUpdateInput{TeamID: &f.teamB.ID}
			ctx := WithIssueRenumbering(ContextWithActor(t.Context(), f.member))
			if mode == "single" {
				ctx = WithIssueRenumbering(f.authCtx(t))
			}
			scans, locks := 0, 0
			attached := false
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if scans == 1 && !attached && f.dialect != "sqlite" {
					attached = true
					f.seedAttachedDoc(t, "move-doc", issue.ID, "")
				}
				if strings.HasPrefix(q, "SELECT record_key FROM ") && len(args) > 1 && args[1] == "documents" && !strings.Contains(q, "FOR UPDATE") {
					scans++
				}
				if strings.Contains(q, "FROM issue_records") && strings.Contains(q, "FOR UPDATE") {
					locks++
				}
			})
			stop := errors.New("move callback")
			check := func() error {
				if f.dialect != "sqlite" && (!attached || locks < 2 || scans < 3) {
					t.Errorf("move reached callback with scans=%d issue locks=%d attached=%t", scans, locks, attached)
				}
				if mode == "single" && scans < 2 {
					t.Error("missing second document read")
				}
				return stop
			}
			var err error
			if mode == "single" {
				_, err = f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{Payload: update}, func(*domain.Bootstrap, *domain.Issue) error { return check() })
			} else {
				ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
				ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, issue.ID), update)
				err = f.view.mutateBoundedIssueBatch(ctx, f.workspace, "issue.batch_updated", domain.BatchIssueUpdateInput{IssueIDs: []string{issue.ID}, Update: update}, func(*domain.Bootstrap) (string, error) { return "", check() })
			}
			if !errors.Is(err, stop) {
				t.Fatalf("move: %v", err)
			}
		})
	}
}

func TestTriageMoveRechecksAttachedDocuments(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "triage-move", 9452, nil)
	const doc = "triage-attachment"
	if f.dialect == "sqlite" {
		f.seedAttachedDoc(t, doc, issue.ID, "")
	}
	f.reloadView(t)
	ctx := WithIssueRenumbering(WithIssueRecordMutations(scaleResourceOutputContext(t), issue.ID))
	ctx = ContextWithIssueSuggestionWrite(ctx, IssueSuggestionWrite{Teams: []string{f.teamB.ID}})
	locks := 0
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM issue_records") && strings.Contains(q, "FOR UPDATE") {
			locks++
			if locks == 1 {
				// Commit the attachment after planning, just before the issue lock.
				f.seedAttachedDoc(t, doc, issue.ID, "")
				return
			}
			peer := beginFenceTx(t, f.SQLiteStore)
			defer peer.Rollback()
			var id string
			err := peer.QueryRowContext(t.Context(), "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=? FOR SHARE NOWAIT", f.workspace, doc).Scan(&id)
			if code := DatabaseErrorCode(err); code != "mysql_3572" && code != "postgres_55P03" {
				t.Errorf("document not locked for update before issue: %v", err)
			}
		}
		if f.dialect != "sqlite" && strings.Contains(q, "INSERT INTO issue_number_sequences") && locks < 2 {
			t.Error("reserved number before replanning attachments")
		}
	})
	stop := errors.New("triage move callback")
	err := f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestion_accepted", "move", nil, func(data *domain.Bootstrap) error {
		if len(data.Documents) != 1 || data.Documents[0].ID != doc || f.dialect != "sqlite" && locks < 2 {
			t.Errorf("callback saw %d documents after %d issue locks", len(data.Documents), locks)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
}

func TestTriageMoveRefreshesDocumentsBeforePlanning(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "triage-early", 9455, nil)
	const doc = "early-attachment"
	if f.dialect == "sqlite" {
		f.seedAttachedDoc(t, doc, issue.ID, "")
	}
	f.reloadView(t)
	ctx := WithIssueRenumbering(WithIssueRecordMutations(scaleResourceOutputContext(t), issue.ID))
	ctx = ContextWithIssueSuggestionWrite(ctx, IssueSuggestionWrite{Teams: []string{f.teamB.ID}})
	stamps := 0
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_cache_revisions") && strings.Contains(q, "FROM workspace_states") {
			stamps++
			if stamps == 1 && f.dialect != "sqlite" {
				// The writer already retained its image. Both SQL reads will see this document.
				f.seedAttachedDoc(t, doc, issue.ID, "")
			}
		}
	})
	stop := errors.New("triage move callback")
	err := f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestion_accepted", "move", nil, func(data *domain.Bootstrap) error {
		if len(data.Documents) != 1 || data.Documents[0].ID != doc || f.dialect != "sqlite" && stamps < 2 {
			t.Errorf("callback saw %d documents after %d stamps", len(data.Documents), stamps)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
}

func TestTriageMoveRechecksInlineStamp(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "triage-inline", 9460, nil)
	attach := func() {
		// Duplicate IDs keep the collection in the workspace root.
		doc := domain.Document{ID: "inline-doc", Title: "Inline", Creator: f.member, IssueID: issue.ID, IssueTeamID: f.teamA.ID}
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "inline documents"), f.workspace, "test.seed_doc", doc.ID, nil, func(data *domain.Bootstrap) error {
			data.Documents = append(data.Documents, doc, doc)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if inline, err := metadataFieldStoredInline(t.Context(), f.db, f.dialect, f.workspace, "documents"); err != nil || !inline {
			t.Fatalf("inline=%t: %v", inline, err)
		}
	}
	if f.dialect == "sqlite" {
		attach()
	}
	f.reloadView(t)
	ctx := WithIssueRenumbering(WithIssueRecordMutations(scaleResourceOutputContext(t), issue.ID))
	ctx = ContextWithIssueSuggestionWrite(ctx, IssueSuggestionWrite{Teams: []string{f.teamB.ID}})
	stamped, roots := false, 0
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_cache_revisions") && strings.Contains(q, "FROM workspace_states") {
			stamped = true
		}
		if strings.Contains(q, "FROM workspace_states WHERE workspace_key=(SELECT") && strings.Contains(q, "FOR UPDATE") {
			roots++
			if roots == 1 {
				if !stamped {
					t.Fatal("expected the initial stamp before the root lock")
				}
				attach()
			}
		}
	})
	stop := errors.New("checked inline attachments")
	err := f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestion_accepted", issue.ID, nil, func(data *domain.Bootstrap) error {
		if len(data.Documents) != 2 || data.Documents[0].ID != "inline-doc" || f.dialect != "sqlite" && roots < 2 {
			t.Errorf("callback saw %d documents after %d root checks", len(data.Documents), roots)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
}

func TestTriageMoveWhileUnrelatedDocumentLocked(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	other := f.seedIssue(t, "triage-other", 9458, nil)
	issue := f.seedIssue(t, "triage-target", 9459, nil)
	f.seedAttachedDoc(t, "a-unrelated", other.ID, "")
	f.seedAttachedDoc(t, "z-attached", issue.ID, "")
	f.reloadView(t)
	if f.dialect != "sqlite" {
		peer := beginFenceTx(t, f.SQLiteStore)
		defer peer.Rollback()
		row := pairMetadataRow(f.workspace, "documents", "a-unrelated")
		var id string
		if err := peer.QueryRowContext(t.Context(), row.query+" FOR UPDATE", row.args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 10*time.Second)
	defer cancel()
	ctx = WithIssueRenumbering(WithIssueRecordMutations(ctx, issue.ID))
	ctx = ContextWithIssueSuggestionWrite(ctx, IssueSuggestionWrite{Teams: []string{f.teamB.ID}})
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "metadata_catalog_relations") && strings.Contains(q, "FOR UPDATE") {
			t.Error("attachment discovery must be a nonlocking read")
		}
	})
	err := f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestion_accepted", issue.ID, nil, func(data *domain.Bootstrap) error {
		if len(data.Documents) != 1 || data.Documents[0].ID != "z-attached" {
			return errors.New("expected only the target issue's document")
		}
		item := &data.Issues[0]
		item.Team, item.State, item.Number = f.teamB, f.stateB1, data.NextIssueNumber
		item.Identifier = fmt.Sprintf("%s-%d", item.Team.Key, item.Number)
		data.Documents[0].IssueTeamID = f.teamB.ID
		data.Documents[0].InheritedTeamIDs = []string{f.teamA.ID, f.teamB.ID}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var team string
	if err := f.db.QueryRowContext(ctx, "SELECT team_id FROM issue_records WHERE workspace_key=? AND id=?", f.workspace, issue.ID).Scan(&team); err != nil || team != f.teamB.ID {
		t.Fatalf("committed team %q: %v", team, err)
	}
}

func TestTriageAttachmentStatementCount(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "triage-count", 9457, nil)
	f.reloadView(t)
	check := func(move, automatic bool, documents int) {
		t.Helper()
		ctx := WithIssueRecordMutations(scaleResourceOutputContext(t), issue.ID)
		input := IssueSuggestionWrite{Complete: automatic, HistoryHeads: automatic}
		if move {
			ctx = WithIssueRenumbering(ctx)
			input.Teams = []string{f.teamB.ID}
		}
		ctx = ContextWithIssueSuggestionWrite(ctx, input)
		count := 0
		ctx = WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "workspace_states") || strings.Contains(q, "workspace_metadata_records") ||
				strings.Contains(q, "metadata_catalog_") || strings.Contains(q, "record_journal_coverage") {
				count++
			}
		})
		// Combined stamp and coverage, then root and two membership reads for moves.
		want := 1
		if move && f.dialect != "sqlite" {
			want += 3
			if documents > 0 {
				want++ // One batch of document primary keys.
			}
		}
		stop := errors.New("checked triage planning")
		err := f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestion_accepted", issue.ID, nil, func(data *domain.Bootstrap) error {
			if count != want || len(data.Documents) != documents {
				t.Errorf("move=%t: %d planning statements (want %d), %d documents (want %d)", move, count, want, len(data.Documents), documents)
			}
			return stop
		})
		if !errors.Is(err, stop) {
			t.Fatal(err)
		}
	}
	check(false, false, 0)
	check(true, true, 0)
	check(true, false, 0)
	f.seedAttachedDoc(t, "triage-z", issue.ID, "")
	f.seedAttachedDoc(t, "triage-a", issue.ID, "")
	f.reloadView(t)
	check(true, false, 2)
}

func TestTriageProjectWaitsBeforeIssue(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "triage-project", 9456, nil)
	f.reloadView(t)
	ctx := WithIssueRecordMutations(scaleResourceOutputContext(t), issue.ID)
	ctx = ContextWithIssueSuggestionWrite(ctx, IssueSuggestionWrite{Projects: []string{f.project.ID}})
	accept := func() error {
		return f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestion_accepted", issue.ID, nil, func(data *domain.Bootstrap) error {
			data.Issues[0].Project = &domain.ProjectSummary{ID: f.project.ID}
			return nil
		})
	}
	if f.dialect == "sqlite" {
		if err := accept(); err != nil {
			t.Fatal(err)
		}
		return
	}
	requireLockOrder(t, f.scaleFixture, pairMetadataRow(f.workspace, "projects", f.project.ID), pairIssueRow(f.workspace, issue.ID), accept)
}

func TestTriageReplansAutomaticProjects(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	a := f.seedIssue(t, "triage-auto-a", 9453, nil)
	b := f.seedIssue(t, "triage-auto-b", 9454, nil)
	f.reloadView(t)
	ctx := WithIssueRecordMutations(scaleResourceOutputContext(t), a.ID, b.ID)
	ctx = ContextWithIssueSuggestionWrite(ctx, IssueSuggestionWrite{Complete: true})
	calls := 0
	var firstWork int
	relocked := false
	var locked []string
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.Contains(q, "FROM workspace_metadata_records") && strings.Contains(q, "FOR SHARE") {
			for _, arg := range args {
				if arg == "ci-project-00" || arg == f.project.ID {
					locked = append(locked, arg.(string))
				}
			}
		}
		if strings.Contains(q, "FROM issue_records") && strings.Contains(q, "FOR UPDATE") && calls == 1 {
			relocked = true
			if !slices.Equal(locked, []string{"ci-project-00", f.project.ID}) {
				t.Errorf("project locks before second issue pass: %v", locked)
			}
		}
	})
	err := f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestions_generated", a.ID, nil, func(data *domain.Bootstrap) error {
		calls++
		// Both callbacks have identical inputs. Only the SQL lock plan changes.
		if used := f.view.MetadataWorkUsedForTesting(); calls == 1 {
			firstWork = used
		} else if used > firstWork {
			t.Errorf("project retry holds %d bytes, first attempt held %d", used, firstWork)
		}
		if len(data.Issues) != 2 {
			t.Fatalf("got %d issues, want both assignments", len(data.Issues))
		}
		data.Issues[0].Project = &domain.ProjectSummary{ID: f.project.ID}
		data.Issues[1].Project = &domain.ProjectSummary{ID: "ci-project-00"}
		return nil
	})
	want := 2
	if f.dialect == "sqlite" {
		want = 1
	}
	if err != nil || calls != want || relocked != (want == 2) {
		t.Fatalf("automatic assignments ran %d times, second issue lock=%t: %v", calls, relocked, err)
	}
}

// A document written past the journal is not in the catalog of relations. A move
// must still find it, or its previous team could go on reading it.
func TestIssueMoveFindsUncataloguedDocument(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "move-uncatalogued", 9461, nil)
	f.seedAttachedDoc(t, "uncatalogued-doc", issue.ID, "")
	f.reloadView(t)
	ctx := WithIssueRenumbering(f.authCtx(t))
	if result, err := f.db.ExecContext(t.Context(), `DELETE FROM metadata_catalog_relations WHERE workspace_key=? AND field='documents' AND relation='issueId'`, f.workspace); err != nil {
		t.Fatal(err)
	} else if n, err := result.RowsAffected(); err != nil || n == 0 {
		t.Fatalf("removed %d relations: %v", n, err)
	}
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, f.workspace); err != nil {
		t.Fatal(err)
	}
	stop, found := errors.New("move callback"), false
	_, err := f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &f.teamB.ID}}, func(data *domain.Bootstrap, _ *domain.Issue) error {
		found = slices.ContainsFunc(data.Documents, func(doc domain.Document) bool { return doc.ID == "uncatalogued-doc" })
		return stop
	})
	if !errors.Is(err, stop) || !found {
		t.Fatalf("move found the attached document %t: %v", found, err)
	}
}

func TestIssueNoticeInputsDuringJournalGap(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "notice-inputs", 9462, func(item *domain.Issue) {
		item.SubscriberIDs = []string{f.mentionUser.ID}
	})
	f.reloadView(t)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer notice inputs"), f.workspace, "test.sla", "", nil, func(data *domain.Bootstrap) error {
		data.PushSubscriptions = []domain.PushSubscription{
			{ID: "push-other", UserID: "other", Enabled: true},
			{ID: "push-test", UserID: f.mentionUser.ID, Enabled: true},
		}
		data.IssueSLAs = []domain.IssueSLA{
			{ID: "sla-other", IssueID: "other", Status: "active"},
			{ID: "sla-test", IssueID: issue.ID, Status: "breached"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f.scaleFixture, f.workspace)
	ctx := f.authCtxLiveEpoch(t)
	for field, relation := range map[string]string{"pushSubscriptions": "userId", "issueSlas": "issueId"} {
		result, err := f.db.ExecContext(ctx, "DELETE FROM metadata_catalog_relations WHERE workspace_key=? AND field=? AND relation=?", f.workspace, field, relation)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 2 {
			t.Fatalf("%s relations=%d err=%v", field, n, err)
		}
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", f.workspace); err != nil {
		t.Fatal(err)
	}
	// Include more recipients than one key batch. Each field needs one filtered read.
	ids := []string{f.mentionUser.ID}
	for i := range recordFenceBatch {
		ids = append(ids, fmt.Sprintf("recipient-%d", i))
	}
	check := func() {
		t.Helper()
		reads := 0
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "FROM workspace_metadata_records") && (strings.Contains(q, "userId") || strings.Contains(q, "issueId")) {
				reads++
			}
		})
		stop := errors.New("checked notice inputs")
		scope := IssueMutationScope{Payload: domain.IssueUpdateInput{SubscriberIDs: &ids}}
		_, err := f.view.UpdateIssueRecord(observed, f.workspace, issue.ID, nil, scope, func(data *domain.Bootstrap, _ *domain.Issue) error {
			if len(data.PushSubscriptions) != 1 || data.PushSubscriptions[0].UserID != f.mentionUser.ID || !data.PushSubscriptions[0].Enabled {
				t.Errorf("expected the subscriber's enabled push subscription, got %d subscriptions", len(data.PushSubscriptions))
			}
			if len(data.IssueSLAs) != 1 || data.IssueSLAs[0].ID != "sla-test" || data.IssueSLAs[0].IssueID != issue.ID || data.IssueSLAs[0].Status != "breached" {
				t.Errorf("expected the issue's breached SLA, got %d SLAs", len(data.IssueSLAs))
			}
			return stop
		})
		if !errors.Is(err, stop) || reads != 2 {
			t.Fatalf("filtered notice reads=%d, want 2: %v", reads, err)
		}
	}
	check()
	if err := f.view.WithdrawInstalledWorkspaceForTesting(f.workspace); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestIssueNoticeInputStatementCount(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "notice-count", 9463, func(item *domain.Issue) { item.CycleID = &f.cycle.ID })
	f.reloadView(t)
	ctx := f.authCtx(t)
	stop := errors.New("checked input count")
	check := func(want int) {
		t.Helper()
		count, reading := 0, false
		observed := WithSQLStatementObserver(ctx, func(q string) {
			switch {
			case strings.HasPrefix(q, "SELECT id,data FROM issue_records"):
				reading = true
			case strings.Contains(q, "FROM workspace_content_records"):
				reading = false
			case reading:
				count++
			}
		})
		title := "Edited"
		_, err := f.view.UpdateIssueRecord(observed, f.workspace, issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}},
			func(*domain.Bootstrap, *domain.Issue) error { return stop })
		if !errors.Is(err, stop) || count != want {
			t.Fatalf("statements between issue lock and inbox=%d, want %d: %v", count, want, err)
		}
	}
	check(1) // Installed copy: stamp with coverage.
	src, err := f.view.retainMetadataLogicalSource(ctx, f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	src.behind.Store(true)
	src.Release()
	check(8) // Stamp, root, policy, two catalog checks, two relation reads and one key refresh.
	if err := f.view.WithdrawInstalledWorkspaceForTesting(f.workspace); err != nil {
		t.Fatal(err)
	}
	check(7) // Without an installed copy the stamp read is unnecessary.
}

func TestIssueCreateSelectedReferences(t *testing.T) {
	for _, mode := range []string{"default", "fallback", "labels", "template"} {
		t.Run(mode, func(t *testing.T) {
			f, p := projectIssueFixture(t)
			ws := f.data.Workspace.URLKey
			p.input.ProjectID, p.input.StateID = nil, nil
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.create_defaults", "", nil, func(data *domain.Bootstrap) error {
				settings := data.TeamSettings[p.input.TeamID]
				settings.TeamID, settings.DefaultStateID = p.input.TeamID, "ci-state-0"
				if mode == "fallback" {
					// A team workflow supersedes the shared default. The first
					// state by position, name and ID need not be stored first.
					settings.DefaultStateID = "state_backlog"
					for _, id := range []string{"ready-b", "ready-a"} {
						data.States = append(data.States, domain.WorkflowState{ID: id, TeamID: p.input.TeamID, Name: "Ready", Type: "unstarted", Position: 1})
					}
				}
				data.TeamSettings[p.input.TeamID] = settings
				data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: "create-template", StateID: "ci-state-1", LabelIDs: []string{"ci-label-0"}})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p.store = coldIncrementalReloadedView(t, f, ws)
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			state := "ci-state-0"
			switch mode {
			case "default":
				ctx = p.bind(t)
			case "fallback":
				ctx = p.bind(t)
				state = "ready-a"
			case "labels":
				p.input.LabelIDs = []string{"ci-label-0"}
			case "template":
				p.input.TemplateID = "create-template"
				state = "ci-state-1"
			}
			if mode == "fallback" {
				ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
					if strings.HasPrefix(query, "SELECT field,record_key FROM workspace_metadata_records") && strings.HasSuffix(query, " FOR SHARE NOWAIT") {
						if len(args) != 3 || args[1] != "states" || args[2] != state {
							t.Error("expected only the workflow fallback in the lock plan")
						}
					}
				})
			}
			stop := errors.New("selected")
			_, err := p.create(ctx, func(data *domain.Bootstrap) error {
				if f.dialect != "sqlite" {
					probe := func(field, key string) {
						tx := beginFenceTx(t, f.SQLiteStore)
						defer tx.Rollback()
						var id string
						err := tx.QueryRowContext(t.Context(), "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=? FOR UPDATE NOWAIT", ws, field, key).Scan(&id)
						if !errors.Is(workflowLockError(tx, err), ErrConcurrentWrite) {
							t.Errorf("expected shared lock on %s/%s, got %v", field, key, err)
						}
					}
					probe("states", state)
					if mode == "labels" || mode == "template" {
						probe("labels", "ci-label-0")
					}
				}
				return stop
			})
			if !errors.Is(err, stop) {
				t.Fatalf("create: %v", err)
			}
		})
	}
}
