package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type issueRowSQLCounts struct {
	total         int
	rootBody      int
	metaBody      int
	recipients    int
	stampCoverage int
}

type issueRowSQLObserver struct {
	mu     sync.Mutex
	counts issueRowSQLCounts
}

func (o *issueRowSQLObserver) observe(ctx context.Context) context.Context {
	return WithSQLStatementObserver(ctx, func(query string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.counts.total++
		if strings.Contains(query, "FROM workspace_states") && strings.Contains(query, "CASE WHEN") {
			o.counts.rootBody++
		}
		if strings.HasPrefix(query, "SELECT field,record_key,collection_order,data FROM workspace_metadata_records") {
			o.counts.metaBody++
		}
		if strings.Contains(query, "FROM workspace_metadata_records") && strings.Contains(query, "triggerType") {
			o.counts.recipients++
		}
		if strings.Contains(query, "workspace_cache_revisions") && strings.Contains(query, "record_journal_coverage") {
			o.counts.stampCoverage++
		}
	})
}

func (o *issueRowSQLObserver) snapshot() issueRowSQLCounts {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.counts
}

type issueRowCopyFixture struct {
	scaleFixture
	view        *SQLiteStore
	workspace   string
	workspaceID string
	member      domain.User
	token       string
	teamA       domain.Team
	teamB       domain.Team
	stateA1     domain.WorkflowState
	stateA2     domain.WorkflowState
	stateB1     domain.WorkflowState
	labelA      domain.IssueLabel
	labelB      domain.IssueLabel
	project     domain.Project
	milestone   domain.ProjectMilestone
	cycle       domain.Cycle
	mentionUser domain.User
}

func newIssueRowCopyFixture(t *testing.T, withWebhook bool) *issueRowCopyFixture {
	t.Helper()
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	now := time.Now().UTC().Truncate(time.Second)
	cf := &issueRowCopyFixture{
		scaleFixture: f,
		workspace:    ws,
		member:       member,
		token:        token,
		teamB:        domain.Team{ID: "copy-team-b", Name: "Destination Team", Key: "DST", Color: "#336699"},
		stateA2:      domain.WorkflowState{ID: "copy-state-a2", Name: "In Review", Type: "started", Position: 80},
		stateB1:      domain.WorkflowState{ID: "copy-state-b1", TeamID: "copy-team-b", Name: "Dest Todo", Type: "unstarted", Position: 10},
		labelA:       domain.IssueLabel{ID: "copy-label-a", Name: "SharedBug", Color: "#cc0000", CreatedAt: now},
		labelB:       domain.IssueLabel{ID: "copy-label-b", Name: "SharedBug", Color: "#00cc00", Scope: "copy-team-b", CreatedAt: now},
		milestone:    domain.ProjectMilestone{ID: "copy-milestone-1", ProjectID: "copy-project-1", Name: "M1"},
		cycle:        domain.Cycle{ID: "copy-cycle-1", Number: 42, Name: "Cycle 42", Status: "current", StartsAt: now.Add(-24 * time.Hour), EndsAt: now.Add(6 * 24 * time.Hour), CreatedAt: now, UpdatedAt: now},
		mentionUser:  domain.User{ID: "copy-mention-user", Name: "Mina Mention", DisplayName: "Mina Mention", Email: "mina@example.test", Active: true},
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.issue_row_copy", "", nil, func(data *domain.Bootstrap) error {
		cf.workspaceID = data.Workspace.ID
		cf.teamA = data.Teams[0]
		cf.stateA1 = data.States[0]
		cf.stateA2.TeamID = cf.teamA.ID
		cf.labelA.Scope = cf.teamA.ID
		cf.cycle.TeamID = cf.teamA.ID
		cf.project = domain.Project{
			ID:         "copy-project-1",
			Name:       "Copy Project",
			TeamIDs:    []string{cf.teamA.ID, cf.teamB.ID},
			Milestones: []domain.ProjectMilestone{cf.milestone},
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		data.Teams = append(data.Teams, cf.teamB)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[cf.teamB.ID] = domain.TeamSettings{TeamID: cf.teamB.ID, DefaultStateID: cf.stateB1.ID, Access: "workspace"}
		data.States = append(data.States, cf.stateA2, cf.stateB1)
		data.Labels = append(data.Labels, cf.labelA, cf.labelB)
		data.Projects = append(data.Projects, cf.project)
		data.Cycles = append(data.Cycles, cf.cycle)
		data.Users = append(data.Users, cf.mentionUser)
		data.Members = append(data.Members, domain.WorkspaceMember{User: cf.mentionUser, Role: "member", Status: "active", JoinedAt: now})
		if withWebhook {
			data.Webhooks = append(data.Webhooks, domain.Webhook{
				ID:        "copy-webhook-1",
				Name:      "Issue Hook",
				URL:       "https://hooks.example.test/issues",
				Enabled:   true,
				CreatorID: member.ID,
				CreatedAt: now,
				UpdatedAt: now,
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cf.view = coldIncrementalReloadedView(t, f, ws)
	return cf
}

func (f *issueRowCopyFixture) reloadView(t *testing.T) {
	t.Helper()
	f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.workspace)
}

func (f *issueRowCopyFixture) authCtx(t *testing.T) context.Context {
	t.Helper()
	authority := admittedAuthority(t, f.view, f.workspace, f.member.ID, f.token, 30*24*time.Hour, nil)
	return WithWriteAuthority(ContextWithActor(t.Context(), f.member), authority)
}

func (f *issueRowCopyFixture) authCtxLiveEpoch(t *testing.T) context.Context {
	t.Helper()
	authority := admittedAuthority(t, f.view, f.workspace, f.member.ID, f.token, 30*24*time.Hour, nil)
	var epoch int64
	if err := f.db.QueryRowContext(t.Context(), `SELECT COALESCE(epoch,0) FROM workspace_authz_epochs WHERE workspace_id=?`, f.workspaceID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	copied := *authority
	copied.epoch = strconv.FormatInt(epoch, 10)
	if copied.homeID == f.workspaceID {
		copied.homeEpoch = copied.epoch
	}
	return WithWriteAuthority(ContextWithActor(t.Context(), f.member), &copied)
}

func (f *issueRowCopyFixture) seedIssue(t *testing.T, id string, number int, mutate func(*domain.Issue)) domain.Issue {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	issue := domain.Issue{
		ID:            id,
		Identifier:    fmt.Sprintf("%s-%d", f.teamA.Key, number),
		Number:        number,
		Version:       1,
		Title:         "Original " + id,
		Team:          f.teamA,
		State:         f.stateA1,
		Creator:       f.member,
		SubscriberIDs: []string{f.member.ID},
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if mutate != nil {
		mutate(&issue)
	}
	if err := f.ImportIssues(t.Context(), f.workspace, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	return issue
}

func (f *issueRowCopyFixture) seedAttachedDoc(t *testing.T, docID, issueID, customMarker string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	doc := domain.Document{
		ID:               docID,
		SlugID:           docID,
		Title:            "Doc " + docID,
		Content:          "Body",
		Creator:          f.member,
		IssueID:          issueID,
		IssueTeamID:      f.teamA.ID,
		InheritedTeamIDs: []string{f.teamA.ID},
		ProjectIDs:       []string{f.project.ID},
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "seed doc"), f.workspace, "test.seed_doc", docID, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, doc)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if customMarker != "" {
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, f.workspace, docID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		obj["customMarker"] = json.RawMessage(strconv.Quote(customMarker))
		patched, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='documents' AND record_key=?`, patched, f.workspace, docID); err != nil {
			t.Fatal(err)
		}
	}
}

// When the installed copy matches the transaction's metadata stamp and journal
// coverage, issue edits read teams, states, labels, projects, cycles, users,
// and webhook recipients from that copy instead of querying metadata rows.
func TestIssueRowWriteUsesInstalledCopyWhenCurrent(t *testing.T) {
	f := newIssueRowCopyFixture(t, true)
	parent := f.seedIssue(t, "copy-parent", 9100, nil)
	issue := f.seedIssue(t, "copy-target", 9101, func(item *domain.Issue) {
		item.Labels = []domain.IssueLabel{f.labelA}
	})
	f.seedAttachedDoc(t, "copy-doc-1", issue.ID, "preserve-raw-bytes")
	f.reloadView(t)

	var events []domain.DomainEvent
	f.view.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		events = append(events, event)
	})
	defer f.view.SetWebhookSink(nil)

	runEdit := func(t *testing.T, id string, scope IssueMutationScope, mutate func(*domain.Bootstrap, *domain.Issue) error) (domain.Issue, issueRowSQLCounts) {
		t.Helper()
		var obs issueRowSQLObserver
		ctx := obs.observe(f.authCtx(t))
		got, err := f.view.UpdateIssueRecord(ctx, f.workspace, id, nil, scope, mutate)
		if err != nil {
			t.Fatalf("update %s: %v", id, err)
		}
		return got, obs.snapshot()
	}

	t.Run("title-and-webhook-recipients", func(t *testing.T) {
		events = nil
		title := "Edited Title"
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, item *domain.Issue) error {
			item.Title = title
			return nil
		})
		if got.Title != title {
			t.Fatalf("title=%q, want %q", got.Title, title)
		}
		if counts.rootBody != 0 || counts.metaBody != 0 || counts.recipients != 0 || counts.stampCoverage == 0 {
			t.Fatalf("expected installed copy path, got counts=%+v", counts)
		}
		if len(events) != 1 || len(events[0].PreviousValues) == 0 {
			t.Fatalf("webhook previous values not captured on copy path: %+v", events)
		}
	})

	t.Run("state", func(t *testing.T) {
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{StateID: &f.stateA2.ID}, IncludeFamily: true}, func(data *domain.Bootstrap, item *domain.Issue) error {
			idx := slices.IndexFunc(data.States, func(s domain.WorkflowState) bool { return s.ID == f.stateA2.ID })
			if idx < 0 {
				return errors.New("state missing from copy inputs")
			}
			item.State = data.States[idx]
			return nil
		})
		if got.State.ID != f.stateA2.ID || counts.rootBody != 0 || counts.metaBody != 0 || counts.recipients != 0 {
			t.Fatalf("state=%q counts=%+v", got.State.ID, counts)
		}
	})

	t.Run("labels", func(t *testing.T) {
		ids := []string{f.labelA.ID}
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{LabelIDs: &ids}}, func(data *domain.Bootstrap, item *domain.Issue) error {
			idx := slices.IndexFunc(data.Labels, func(l domain.IssueLabel) bool { return l.ID == f.labelA.ID })
			if idx < 0 {
				return errors.New("label missing from copy inputs")
			}
			item.Labels = []domain.IssueLabel{data.Labels[idx]}
			return nil
		})
		if len(got.Labels) != 1 || got.Labels[0].ID != f.labelA.ID || counts.rootBody != 0 || counts.metaBody != 0 {
			t.Fatalf("labels=%+v counts=%+v", got.Labels, counts)
		}
	})

	t.Run("project-and-milestone", func(t *testing.T) {
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{ProjectID: &f.project.ID, ProjectMilestoneID: &f.milestone.ID}}, func(data *domain.Bootstrap, item *domain.Issue) error {
			idx := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == f.project.ID })
			if idx < 0 || !slices.ContainsFunc(data.Projects[idx].Milestones, func(m domain.ProjectMilestone) bool { return m.ID == f.milestone.ID }) {
				return errors.New("project or milestone missing from copy inputs")
			}
			item.Project = &domain.ProjectSummary{ID: data.Projects[idx].ID, Name: data.Projects[idx].Name}
			item.ProjectMilestoneID = &f.milestone.ID
			return nil
		})
		if got.Project == nil || got.Project.ID != f.project.ID || got.ProjectMilestoneID == nil || *got.ProjectMilestoneID != f.milestone.ID {
			t.Fatalf("project=%+v milestone=%v", got.Project, got.ProjectMilestoneID)
		}
		if counts.rootBody != 0 || counts.metaBody != 0 {
			t.Fatalf("expected copy path on project edit, counts=%+v", counts)
		}
	})

	t.Run("cycle", func(t *testing.T) {
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{CycleID: &f.cycle.ID}}, func(data *domain.Bootstrap, item *domain.Issue) error {
			if !slices.ContainsFunc(data.Cycles, func(c domain.Cycle) bool { return c.ID == f.cycle.ID }) {
				return errors.New("cycle missing from copy inputs")
			}
			item.CycleID = &f.cycle.ID
			return nil
		})
		if got.CycleID == nil || *got.CycleID != f.cycle.ID || counts.rootBody != 0 || counts.metaBody != 0 {
			t.Fatalf("cycle=%v counts=%+v", got.CycleID, counts)
		}
	})

	t.Run("parent", func(t *testing.T) {
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{ParentID: &parent.ID}, IncludeFamily: true, NewParentID: parent.ID}, func(_ *domain.Bootstrap, item *domain.Issue) error {
			item.ParentID = &parent.ID
			return nil
		})
		if got.ParentID == nil || *got.ParentID != parent.ID || counts.rootBody != 0 || counts.metaBody != 0 {
			t.Fatalf("parent=%v counts=%+v", got.ParentID, counts)
		}
	})

	t.Run("mentions", func(t *testing.T) {
		desc := "Ping @" + f.mentionUser.Email + " please"
		descData := map[string]any{
			"type": "doc",
			"content": []any{
				map[string]any{"type": "mention", "attrs": map[string]any{"userId": f.mentionUser.ID}},
			},
		}
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{Description: &desc, DescriptionData: descData}}, func(data *domain.Bootstrap, item *domain.Issue) error {
			if !slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == f.mentionUser.ID }) {
				return errors.New("mentioned user missing from copy inputs")
			}
			item.Description = desc
			return nil
		})
		if got.Description != desc || counts.rootBody != 0 || counts.metaBody != 0 {
			t.Fatalf("desc=%q counts=%+v", got.Description, counts)
		}
	})

	t.Run("team-move-with-document-and-label-remap", func(t *testing.T) {
		got, counts := runEdit(t, issue.ID, IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &f.teamB.ID}}, func(data *domain.Bootstrap, item *domain.Issue) error {
			teamIdx := slices.IndexFunc(data.Teams, func(tm domain.Team) bool { return tm.ID == f.teamB.ID })
			if teamIdx < 0 {
				return errors.New("destination team missing from copy inputs")
			}
			labelIdx := slices.IndexFunc(data.Labels, func(l domain.IssueLabel) bool { return l.ID == f.labelB.ID })
			if labelIdx < 0 {
				return errors.New("same-named destination label missing from copy inputs")
			}
			stateIdx := slices.IndexFunc(data.States, func(s domain.WorkflowState) bool { return s.ID == f.stateB1.ID })
			if stateIdx < 0 {
				return errors.New("destination state missing from copy inputs")
			}
			docIdx := slices.IndexFunc(data.Documents, func(d domain.Document) bool { return d.ID == "copy-doc-1" })
			if docIdx < 0 {
				return errors.New("attached document missing from copy inputs")
			}
			item.Team = data.Teams[teamIdx]
			item.State = data.States[stateIdx]
			item.Labels = []domain.IssueLabel{data.Labels[labelIdx]}
			data.Documents[docIdx].IssueTeamID = f.teamB.ID
			data.Documents[docIdx].InheritedTeamIDs = []string{f.teamA.ID, f.teamB.ID}
			return nil
		})
		if got.Team.ID != f.teamB.ID || len(got.Labels) != 1 || got.Labels[0].ID != f.labelB.ID {
			t.Fatalf("move result team=%q labels=%+v", got.Team.ID, got.Labels)
		}
		if counts.rootBody != 0 || counts.recipients != 0 || counts.metaBody > 2 {
			t.Fatalf("expected copy path on team move (at most 1 locked document refresh per attempt), counts=%+v", counts)
		}
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key='copy-doc-1'`, f.workspace).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		if obj["issueTeamId"] != f.teamB.ID || obj["customMarker"] != "preserve-raw-bytes" {
			t.Fatalf("document scope patch did not preserve raw fields: %s", raw)
		}
	})

	t.Run("bulk-edit", func(t *testing.T) {
		f.reloadView(t)
		bulkTitle := "Bulk Updated"
		update := domain.IssueUpdateInput{Title: &bulkTitle}
		ctx := WithMetadataOutputOwner(ContextWithActor(t.Context(), f.member), func(close func()) bool { t.Cleanup(close); return true })
		ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, parent.ID), update)
		if err := f.view.mutateBoundedIssueBatch(ctx, f.workspace, "issue.batch_updated", domain.BatchIssueUpdateInput{IssueIDs: []string{parent.ID}, Update: update}, func(data *domain.Bootstrap) (string, error) {
			data.Issues[0].Title = bulkTitle
			return "batch-test", nil
		}); err != nil {
			t.Fatalf("bulk edit: %v", err)
		}
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, f.workspace, parent.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var stored domain.Issue
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		if stored.Title != bulkTitle {
			t.Fatalf("bulk stored title=%q, want %q", stored.Title, bulkTitle)
		}
	})
}

// A label, state, or team changed by another writer between loading the copy
// and taking the row lock is never missed. Coverage gaps from resync also force
// fallback even when workspace_cache_revisions did not advance.
func TestIssueRowWriteDetectsMetadataChangeBeforeLock(t *testing.T) {
	t.Run("label-state-team-changed-before-start", func(t *testing.T) {
		f := newIssueRowCopyFixture(t, false)
		issue := f.seedIssue(t, "stale-start-issue", 9201, nil)
		f.reloadView(t)

		// Another writer changes label, state, and team after f.view loaded its copy.
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer metadata edit"), f.workspace, "test.peer_meta", "", nil, func(data *domain.Bootstrap) error {
			for i := range data.Labels {
				if data.Labels[i].ID == f.labelA.ID {
					data.Labels[i].Name = "RenamedLabel"
				}
			}
			for i := range data.States {
				if data.States[i].ID == f.stateA2.ID {
					data.States[i].Name = "RenamedState"
				}
			}
			for i := range data.Teams {
				if data.Teams[i].ID == f.teamB.ID {
					data.Teams[i].Name = "RenamedTeam"
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		var obs issueRowSQLObserver
		ctx := obs.observe(f.authCtxLiveEpoch(t))
		ids := []string{f.labelA.ID}
		var seenLabel, seenState, seenTeam string
		got, err := f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{
			Payload:       domain.IssueUpdateInput{LabelIDs: &ids, StateID: &f.stateA2.ID, TeamID: &f.teamB.ID},
			IncludeFamily: true,
		}, func(data *domain.Bootstrap, item *domain.Issue) error {
			for _, l := range data.Labels {
				if l.ID == f.labelA.ID {
					seenLabel = l.Name
					item.Labels = []domain.IssueLabel{l}
				}
			}
			for _, st := range data.States {
				if st.ID == f.stateA2.ID {
					seenState = st.Name
					item.State = st
				}
			}
			for _, tm := range data.Teams {
				if tm.ID == f.teamB.ID {
					seenTeam = tm.Name
					item.Team = tm
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if seenLabel != "RenamedLabel" || seenState != "RenamedState" || seenTeam != "RenamedTeam" {
			t.Fatalf("missed metadata change: label=%q state=%q team=%q", seenLabel, seenState, seenTeam)
		}
		counts := obs.snapshot()
		if got.State.Name != "RenamedState" || got.Team.Name != "RenamedTeam" || counts.metaBody == 0 {
			t.Fatalf("result state=%q team=%q counts=%+v", got.State.Name, got.Team.Name, counts)
		}
	})

	t.Run("label-state-team-changed-between-copy-load-and-lock", func(t *testing.T) {
		f := newIssueRowCopyFixture(t, false)
		if f.dialect == "sqlite" {
			t.Skip("SQLite holds a single writer lock from transaction start")
		}
		issue := f.seedIssue(t, "stale-race-issue", 9202, nil)
		f.reloadView(t)

		mutated := false
		ctx := f.authCtxLiveEpoch(t)
		// Run the concurrent writer inside the edit transaction right after
		// reading the unlocked seed issue, before lockReferences runs.
		ctx = WithSQLStatementObserver(ctx, func(query string) {
			if !mutated && strings.HasPrefix(query, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?") {
				mutated = true
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "concurrent peer meta"), f.workspace, "test.peer_race", "", nil, func(data *domain.Bootstrap) error {
					for i := range data.Labels {
						if data.Labels[i].ID == f.labelA.ID {
							data.Labels[i].Name = "RaceLabel"
						}
					}
					for i := range data.States {
						if data.States[i].ID == f.stateA2.ID {
							data.States[i].Name = "RaceState"
						}
					}
					for i := range data.Teams {
						if data.Teams[i].ID == f.teamA.ID {
							data.Teams[i].Name = "RaceTeamA"
						}
					}
					return nil
				}); err != nil {
					t.Errorf("concurrent peer mutation: %v", err)
				}
			}
		})
		// Because teamA rename bumps workspace_authz_epochs, run a policy-neutral
		// label + state change via MutateWorkspace first OR check label+state without
		// bumping the epoch, and verify team change separately.
		ids := []string{f.labelA.ID}
		var seenLabel, seenState, seenTeam string
		_, err := f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{
			Payload:       domain.IssueUpdateInput{LabelIDs: &ids, StateID: &f.stateA2.ID},
			IncludeFamily: true,
		}, func(data *domain.Bootstrap, item *domain.Issue) error {
			for _, l := range data.Labels {
				if l.ID == f.labelA.ID {
					seenLabel = l.Name
					item.Labels = []domain.IssueLabel{l}
				}
			}
			for _, st := range data.States {
				if st.ID == f.stateA2.ID {
					seenState = st.Name
					item.State = st
				}
			}
			for _, tm := range data.Teams {
				if tm.ID == f.teamA.ID {
					seenTeam = tm.Name
				}
			}
			return nil
		})
		// Team rename also advances authz_epoch (which lockWriteAuthority rejects with ErrResourceAccessChanged),
		// proving BOTH that the callback saw the fresh metadata AND that epoch checks remain live.
		if !mutated {
			t.Fatal("concurrent writer hook never ran")
		}
		if seenLabel != "RaceLabel" || seenState != "RaceState" || seenTeam != "RaceTeamA" {
			t.Fatalf("missed concurrent metadata change before lock: label=%q state=%q team=%q (err=%v)", seenLabel, seenState, seenTeam, err)
		}
		if err != nil && !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("unexpected error after concurrent team rename: %v", err)
		}
	})

	t.Run("raw-sql-update-detected", func(t *testing.T) {
		f := newIssueRowCopyFixture(t, false)
		issue := f.seedIssue(t, "raw-sql-issue", 9203, nil)
		f.reloadView(t)

		updatedLabel := f.labelA
		updatedLabel.Name = "RawSQLName"
		raw, err := json.Marshal(updatedLabel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='labels' AND record_key=?`, raw, f.workspace, f.labelA.ID); err != nil {
			t.Fatal(err)
		}
		var seen string
		ids := []string{f.labelA.ID}
		if _, err := f.view.UpdateIssueRecord(f.authCtx(t), f.workspace, issue.ID, nil, IssueMutationScope{
			Payload: domain.IssueUpdateInput{LabelIDs: &ids},
		}, func(data *domain.Bootstrap, item *domain.Issue) error {
			for _, l := range data.Labels {
				if l.ID == f.labelA.ID {
					seen = l.Name
					item.Labels = []domain.IssueLabel{l}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if seen != "RawSQLName" {
			t.Fatalf("raw SQL label update missed: saw %q, want RawSQLName", seen)
		}
	})

	t.Run("resync-coverage-gap-forces-fallback-without-revision-bump", func(t *testing.T) {
		f := newIssueRowCopyFixture(t, false)
		issue := f.seedIssue(t, "resync-gap-issue", 9204, nil)
		f.reloadView(t)
		authority := admittedAuthority(t, f.view, f.workspace, f.member.ID, f.token, 30*24*time.Hour, nil)

		beforeRev, err := f.cacheRevision(t.Context(), f.db, f.workspace, cacheKindMetadata)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.ScheduleRecordJournalResync(t.Context(), f.workspace); err != nil {
			t.Fatal(err)
		}
		afterRev, err := f.cacheRevision(t.Context(), f.db, f.workspace, cacheKindMetadata)
		if err != nil {
			t.Fatal(err)
		}
		if afterRev != beforeRev {
			t.Fatalf("expected ScheduleRecordJournalResync to leave cache revision %d unchanged, got %d", beforeRev, afterRev)
		}
		var epoch int64
		if err := f.db.QueryRowContext(t.Context(), `SELECT COALESCE(epoch,0) FROM workspace_authz_epochs WHERE workspace_id=?`, f.workspaceID).Scan(&epoch); err != nil {
			t.Fatal(err)
		}
		copied := *authority
		copied.epoch = strconv.FormatInt(epoch, 10)
		if copied.homeID == f.workspaceID {
			copied.homeEpoch = copied.epoch
		}
		var obs issueRowSQLObserver
		title := "After Resync"
		ctx := obs.observe(WithWriteAuthority(ContextWithActor(t.Context(), f.member), &copied))
		got, err := f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{
			Payload: domain.IssueUpdateInput{Title: &title},
		}, func(_ *domain.Bootstrap, item *domain.Issue) error {
			item.Title = title
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		counts := obs.snapshot()
		if got.Title != title || counts.rootBody == 0 || counts.metaBody == 0 || counts.stampCoverage == 0 {
			t.Fatalf("coverage gap did not fall back to SQL: title=%q counts=%+v", got.Title, counts)
		}
	})
}

// The installed-copy path and the SQL fallback path must produce identical
// outcomes, events, previous values, and document scope updates across all
// supported edit shapes.
func TestIssueRowWriteCopyAndFallbackParity(t *testing.T) {
	type editCase struct {
		name  string
		scope func(f *issueRowCopyFixture, parentID string) IssueMutationScope
		apply func(f *issueRowCopyFixture, docID, parentID string, data *domain.Bootstrap, item *domain.Issue) error
	}
	title := "Parity Title"
	desc := "Hello @mina@example.test"
	cases := []editCase{
		{
			name: "title",
			scope: func(*issueRowCopyFixture, string) IssueMutationScope {
				return IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}
			},
			apply: func(_ *issueRowCopyFixture, _, _ string, _ *domain.Bootstrap, item *domain.Issue) error {
				item.Title = title
				return nil
			},
		},
		{
			name: "state",
			scope: func(f *issueRowCopyFixture, _ string) IssueMutationScope {
				return IssueMutationScope{Payload: domain.IssueUpdateInput{StateID: &f.stateA2.ID}, IncludeFamily: true}
			},
			apply: func(f *issueRowCopyFixture, _, _ string, data *domain.Bootstrap, item *domain.Issue) error {
				idx := slices.IndexFunc(data.States, func(s domain.WorkflowState) bool { return s.ID == f.stateA2.ID })
				item.State = data.States[idx]
				return nil
			},
		},
		{
			name: "labels",
			scope: func(f *issueRowCopyFixture, _ string) IssueMutationScope {
				ids := []string{f.labelA.ID}
				return IssueMutationScope{Payload: domain.IssueUpdateInput{LabelIDs: &ids}}
			},
			apply: func(f *issueRowCopyFixture, _, _ string, data *domain.Bootstrap, item *domain.Issue) error {
				idx := slices.IndexFunc(data.Labels, func(l domain.IssueLabel) bool { return l.ID == f.labelA.ID })
				item.Labels = []domain.IssueLabel{data.Labels[idx]}
				return nil
			},
		},
		{
			name: "project-milestone",
			scope: func(f *issueRowCopyFixture, _ string) IssueMutationScope {
				return IssueMutationScope{Payload: domain.IssueUpdateInput{ProjectID: &f.project.ID, ProjectMilestoneID: &f.milestone.ID}}
			},
			apply: func(f *issueRowCopyFixture, _, _ string, data *domain.Bootstrap, item *domain.Issue) error {
				idx := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == f.project.ID })
				item.Project = &domain.ProjectSummary{ID: data.Projects[idx].ID, Name: data.Projects[idx].Name}
				item.ProjectMilestoneID = &f.milestone.ID
				return nil
			},
		},
		{
			name: "cycle",
			scope: func(f *issueRowCopyFixture, _ string) IssueMutationScope {
				return IssueMutationScope{Payload: domain.IssueUpdateInput{CycleID: &f.cycle.ID}}
			},
			apply: func(f *issueRowCopyFixture, _, _ string, _ *domain.Bootstrap, item *domain.Issue) error {
				item.CycleID = &f.cycle.ID
				return nil
			},
		},
		{
			name: "parent",
			scope: func(_ *issueRowCopyFixture, parentID string) IssueMutationScope {
				return IssueMutationScope{Payload: domain.IssueUpdateInput{ParentID: &parentID}, IncludeFamily: true, NewParentID: parentID}
			},
			apply: func(_ *issueRowCopyFixture, _, parentID string, _ *domain.Bootstrap, item *domain.Issue) error {
				item.ParentID = &parentID
				return nil
			},
		},
		{
			name: "mention",
			scope: func(*issueRowCopyFixture, string) IssueMutationScope {
				return IssueMutationScope{Payload: domain.IssueUpdateInput{Description: &desc}}
			},
			apply: func(f *issueRowCopyFixture, _, _ string, data *domain.Bootstrap, item *domain.Issue) error {
				if !slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == f.mentionUser.ID }) {
					return errors.New("missing mentioned user")
				}
				item.Description = desc
				return nil
			},
		},
		{
			name: "team-move",
			scope: func(f *issueRowCopyFixture, _ string) IssueMutationScope {
				return IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &f.teamB.ID}}
			},
			apply: func(f *issueRowCopyFixture, docID, _ string, data *domain.Bootstrap, item *domain.Issue) error {
				teamIdx := slices.IndexFunc(data.Teams, func(tm domain.Team) bool { return tm.ID == f.teamB.ID })
				labelIdx := slices.IndexFunc(data.Labels, func(l domain.IssueLabel) bool { return l.ID == f.labelB.ID })
				stateIdx := slices.IndexFunc(data.States, func(s domain.WorkflowState) bool { return s.ID == f.stateB1.ID })
				docIdx := slices.IndexFunc(data.Documents, func(d domain.Document) bool { return d.ID == docID })
				item.Team = data.Teams[teamIdx]
				item.State = data.States[stateIdx]
				item.Labels = []domain.IssueLabel{data.Labels[labelIdx]}
				data.Documents[docIdx].IssueTeamID = f.teamB.ID
				data.Documents[docIdx].InheritedTeamIDs = []string{f.teamA.ID, f.teamB.ID}
				return nil
			},
		},
	}

	normalize := func(issue domain.Issue, tag string) domain.Issue {
		issue.ID = strings.ReplaceAll(issue.ID, tag, "SIDE")
		issue.Identifier = "NORM-1"
		issue.Number = 1
		issue.Title = strings.ReplaceAll(issue.Title, tag, "SIDE")
		if issue.ParentID != nil {
			v := strings.ReplaceAll(*issue.ParentID, tag, "SIDE")
			issue.ParentID = &v
		}
		issue.CreatedAt, issue.UpdatedAt = time.Time{}, time.Time{}
		return issue
	}

	normalizeJSON := func(t *testing.T, raw []byte, tag string) any {
		t.Helper()
		if len(raw) == 0 {
			return nil
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		delete(obj, "updatedAt")
		delete(obj, "createdAt")
		delete(obj, "id")
		delete(obj, "identifier")
		delete(obj, "number")
		b, _ := json.Marshal(obj)
		s := strings.ReplaceAll(string(b), tag, "SIDE")
		var out any
		_ = json.Unmarshal([]byte(s), &out)
		return out
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssueRowCopyFixture(t, true)
			parentCopy := f.seedIssue(t, "parity-parent-sideA", 9300, nil)
			parentFall := f.seedIssue(t, "parity-parent-sideB", 9301, nil)
			issueCopy := f.seedIssue(t, "parity-sideA", 9302, func(item *domain.Issue) { item.Labels = []domain.IssueLabel{f.labelA} })
			issueFall := f.seedIssue(t, "parity-sideB", 9303, func(item *domain.Issue) { item.Labels = []domain.IssueLabel{f.labelA} })
			if tc.name == "team-move" {
				f.seedAttachedDoc(t, "doc-sideA", issueCopy.ID, "same-marker")
				f.seedAttachedDoc(t, "doc-sideB", issueFall.ID, "same-marker")
			}
			f.reloadView(t)

			var lastEvent domain.DomainEvent
			f.view.SetWebhookSink(func(_ string, event domain.DomainEvent) { lastEvent = event })
			defer f.view.SetWebhookSink(nil)

			// 1. Copy path (current, not behind).
			var copyObs issueRowSQLObserver
			gotCopy, err := f.view.UpdateIssueRecord(copyObs.observe(f.authCtx(t)), f.workspace, issueCopy.ID, nil, tc.scope(f, parentCopy.ID), func(data *domain.Bootstrap, item *domain.Issue) error {
				return tc.apply(f, "doc-sideA", parentCopy.ID, data, item)
			})
			if err != nil {
				t.Fatalf("copy path: %v", err)
			}
			copyEvent := lastEvent
			copyCounts := copyObs.snapshot()
			if copyCounts.rootBody != 0 || copyCounts.recipients != 0 || (tc.name != "team-move" && copyCounts.metaBody != 0) {
				t.Fatalf("copy path fell back unexpectedly: %+v", copyCounts)
			}

			// 2. Fallback path (mark installed copy behind).
			f.view.metadataResidency.mu.Lock()
			f.view.metadataResidency.logical[f.workspace].behind.Store(true)
			f.view.metadataResidency.mu.Unlock()

			lastEvent = domain.DomainEvent{}
			var fallObs issueRowSQLObserver
			gotFall, err := f.view.UpdateIssueRecord(fallObs.observe(f.authCtx(t)), f.workspace, issueFall.ID, nil, tc.scope(f, parentFall.ID), func(data *domain.Bootstrap, item *domain.Issue) error {
				return tc.apply(f, "doc-sideB", parentFall.ID, data, item)
			})
			if err != nil {
				t.Fatalf("fallback path: %v", err)
			}
			fallEvent := lastEvent
			fallCounts := fallObs.snapshot()
			if fallCounts.rootBody == 0 || fallCounts.metaBody == 0 {
				t.Fatalf("fallback path did not read SQL inputs: %+v", fallCounts)
			}

			if !reflect.DeepEqual(normalize(gotCopy, "sideA"), normalize(gotFall, "sideB")) {
				t.Fatalf("result mismatch:\ncopy=%+v\nfall=%+v", gotCopy, gotFall)
			}
			if !reflect.DeepEqual(normalizeJSON(t, copyEvent.Payload, "sideA"), normalizeJSON(t, fallEvent.Payload, "sideB")) {
				t.Fatalf("event payload mismatch:\ncopy=%s\nfall=%s", copyEvent.Payload, fallEvent.Payload)
			}
			if !reflect.DeepEqual(normalizeJSON(t, copyEvent.PreviousValues, "sideA"), normalizeJSON(t, fallEvent.PreviousValues, "sideB")) {
				t.Fatalf("previous values mismatch:\ncopy=%s\nfall=%s", copyEvent.PreviousValues, fallEvent.PreviousValues)
			}
			if tc.name == "team-move" {
				var rawCopy, rawFall []byte
				if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key='doc-sideA'`, f.workspace).Scan(&rawCopy); err != nil {
					t.Fatal(err)
				}
				if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key='doc-sideB'`, f.workspace).Scan(&rawFall); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(normalizeJSON(t, rawCopy, "sideA"), normalizeJSON(t, rawFall, "sideB")) {
					t.Fatalf("moved document mismatch:\ncopy=%s\nfall=%s", rawCopy, rawFall)
				}
			}
		})
	}
}

// Inline collections keep their ErrIssueWriteShape handoff to the installed
// workspace writer even when the installed copy is current.
func TestIssueRowWriteInlineFallbackOnCopyPath(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "inline-target", 9400, nil)
	now := time.Now().UTC().Truncate(time.Second)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "inline collections"), f.workspace, "test.inline_cols", "", nil, func(data *domain.Bootstrap) error {
		// Duplicate IDs keep labels and documents inline in workspace_states.
		data.Labels = append(data.Labels,
			domain.IssueLabel{ID: "inline-dup-label", Name: "Dup", Scope: f.teamA.ID, CreatedAt: now},
			domain.IssueLabel{ID: "inline-dup-label", Name: "DupCopy", Scope: f.teamA.ID, CreatedAt: now},
		)
		doc := domain.Document{
			ID: "inline-dup-doc", SlugID: "inline-dup-doc", Title: "Inline Doc",
			Creator: f.member, IssueID: issue.ID, IssueTeamID: f.teamA.ID, InheritedTeamIDs: []string{f.teamA.ID},
			CreatedAt: now, UpdatedAt: now,
		}
		data.Documents = append(data.Documents, doc, doc)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.reloadView(t)

	// Referencing an inline label cannot lock a canonical row -> ErrIssueWriteShape.
	ids := []string{"inline-dup-label"}
	if _, err := f.view.UpdateIssueRecord(f.authCtx(t), f.workspace, issue.ID, nil, IssueMutationScope{
		Payload: domain.IssueUpdateInput{LabelIDs: &ids},
	}, func(_ *domain.Bootstrap, _ *domain.Issue) error {
		return nil
	}); !errors.Is(err, ErrIssueWriteShape) {
		t.Fatalf("inline label edit: got %v, want ErrIssueWriteShape", err)
	}

	// Moving an issue with an inline attached document -> ErrIssueWriteShape.
	if _, err := f.view.UpdateIssueRecord(f.authCtx(t), f.workspace, issue.ID, nil, IssueMutationScope{
		Payload: domain.IssueUpdateInput{TeamID: &f.teamB.ID},
	}, func(data *domain.Bootstrap, item *domain.Issue) error {
		item.Team = f.teamB
		item.State = f.stateB1
		for i := range data.Documents {
			if data.Documents[i].ID == "inline-dup-doc" {
				data.Documents[i].IssueTeamID = f.teamB.ID
				data.Documents[i].InheritedTeamIDs = []string{f.teamB.ID}
			}
		}
		return nil
	}); !errors.Is(err, ErrIssueWriteShape) {
		t.Fatalf("inline document move: got %v, want ErrIssueWriteShape", err)
	}
}
