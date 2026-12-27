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
	"unicode/utf8"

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
	return WithSQLStatementObserver(ctx, o.record)
}

func (o *issueRowSQLObserver) record(query string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.counts.total++
	if strings.Contains(query, "THEN data ELSE NULL END FROM workspace_states") {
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
	epoch, err := readAuthzEpoch(t.Context(), f.db, f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	copied := *authority
	copied.epoch = epoch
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
		if counts.rootBody != 0 || counts.metaBody != 0 || counts.recipients != 0 || counts.stampCoverage != 1 {
			t.Fatalf("expected installed copy path, got counts=%+v", counts)
		}
		t.Logf("title edit SQL statements: %d", counts.total)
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

	t.Run("label-state-team-changed-between-retain-and-lock", func(t *testing.T) {
		f := newIssueRowCopyFixture(t, false)
		if f.dialect == "sqlite" {
			t.Skip("SQLite holds a single writer lock from transaction start")
		}
		issue := f.seedIssue(t, "stale-race-issue", 9202, nil)
		f.reloadView(t)
		ctx := f.authCtx(t)
		src, err := f.view.retainMetadataLogicalSource(ctx, f.workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		base := sourceRefs(src)
		var obs issueRowSQLObserver
		mutated := false
		ctx = WithSQLStatementObserver(ctx, func(query string) {
			obs.record(query)
			if mutated || !strings.HasPrefix(query, "SELECT record_key FROM workspace_metadata_records") {
				return
			}
			mutated = true
			if refs := sourceRefs(src); refs != base+1 {
				t.Errorf("before reference locks: refs=%d want %d", refs, base+1)
			}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "concurrent peer meta"), f.workspace, "test.peer_race", "", nil, func(data *domain.Bootstrap) error {
				for i := range data.Teams {
					if data.Teams[i].ID == f.teamA.ID {
						data.Teams[i].Name = "RaceTeam"
					}
				}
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
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
		ids := []string{f.labelA.ID}
		got, err := f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{
			Payload: domain.IssueUpdateInput{LabelIDs: &ids, StateID: &f.stateA2.ID}, IncludeFamily: true,
		}, func(data *domain.Bootstrap, item *domain.Issue) error {
			for _, team := range data.Teams {
				if team.ID == f.teamA.ID {
					item.Team = team
				}
			}
			for _, l := range data.Labels {
				if l.ID == f.labelA.ID {
					item.Labels = []domain.IssueLabel{l}
				}
			}
			for _, st := range data.States {
				if st.ID == f.stateA2.ID {
					item.State = st
				}
			}
			return nil
		})
		counts := obs.snapshot()
		if err != nil || !mutated || counts.metaBody == 0 || counts.stampCoverage == 0 || sourceRefs(src) != base ||
			len(got.Labels) != 1 || got.Labels[0].Name != "RaceLabel" || got.State.Name != "RaceState" || got.Team.Name != "RaceTeam" {
			t.Fatalf("mutated=%t labels=%v state=%q team=%q counts=%+v refs=%d: %v", mutated, got.Labels, got.State.Name, got.Team.Name, counts, sourceRefs(src), err)
		}
	})

	t.Run("wrapped-sql-update-forces-fallback", func(t *testing.T) {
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
		var obs issueRowSQLObserver
		var seen string
		ids := []string{f.labelA.ID}
		if _, err := f.view.UpdateIssueRecord(obs.observe(f.authCtx(t)), f.workspace, issue.ID, nil, IssueMutationScope{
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
		if counts := obs.snapshot(); seen != "RawSQLName" || counts.metaBody == 0 {
			t.Fatalf("SQL label update: saw %q, want RawSQLName and SQL inputs, counts=%+v", seen, counts)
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
		epoch, err := readAuthzEpoch(t.Context(), f.db, f.workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		copied := *authority
		copied.epoch = epoch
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

// Compare the inputs and outputs of the same store callbacks on both paths.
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
			apply: func(f *issueRowCopyFixture, _, _ string, data *domain.Bootstrap, item *domain.Issue) error {
				if len(data.IssueSLAs) != 1 || data.IssueSLAs[0].IssueID != item.ID || data.IssueSLAs[0].RuleID != "copy-rule" ||
					!slices.ContainsFunc(data.SLARules, func(r domain.SLARule) bool { return r.ID == "copy-rule" && r.TargetMinutes == 60 }) ||
					data.TeamSettings[f.teamB.ID].DefaultStateID != f.stateB1.ID {
					return errors.New("missing SLA or team inputs")
				}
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
				if idx < 0 || !slices.ContainsFunc(data.Projects[idx].Milestones, func(m domain.ProjectMilestone) bool { return m.ID == f.milestone.ID }) {
					return errors.New("missing milestone")
				}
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
			apply: func(f *issueRowCopyFixture, _, _ string, data *domain.Bootstrap, item *domain.Issue) error {
				if !slices.ContainsFunc(data.Cycles, func(c domain.Cycle) bool { return c.ID == f.cycle.ID }) {
					return errors.New("missing cycle")
				}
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
			if tc.name == "title" {
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "SLA fixture"), f.workspace, "test.sla", "", nil, func(data *domain.Bootstrap) error {
					data.SLARules = append(data.SLARules, domain.SLARule{ID: "copy-rule", Enabled: true, TargetMinutes: 60})
					for _, id := range []string{issueCopy.ID, issueFall.ID} {
						data.IssueSLAs = append(data.IssueSLAs, domain.IssueSLA{ID: "sla-" + id, IssueID: id, RuleID: "copy-rule", Status: "active"})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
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
		if len(data.Documents) != 2 || data.Documents[0].ID != "inline-dup-doc" || data.Documents[1].ID != "inline-dup-doc" {
			return fmt.Errorf("inline move inputs: %+v", data.Documents)
		}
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

// The second family read follows the issue and state locks. Resume it once
// the other writer holds the store lock and needs the same SQL resource.
func TestIssueRowWriteConcurrentWorkspaceWriter(t *testing.T) {
	f := newIssueRowFixture(t)
	ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
	defer cancel()
	waiting := make(chan struct{})
	ready := sync.OnceFunc(func() { close(waiting) })
	other := func() error {
		ctx := WithSQLStatementObserver(ctx, func(query string) {
			if strings.Contains(query, "field='states' ORDER BY") && strings.HasSuffix(query, " FOR UPDATE") {
				ready()
			}
		})
		return f.view.DeleteWorkflowStateRecords(ctx, f.workspace, f.state.TeamID, func(data *domain.Bootstrap, _ bool) (domain.WorkflowState, *domain.WorkflowState, error) {
			for _, state := range data.States {
				if state.ID == "ci-state-0" {
					return state, nil, nil
				}
			}
			return domain.WorkflowState{}, nil, errors.New("missing fixture state")
		})
	}
	if f.dialect == "sqlite" {
		f.db.SetMaxOpenConns(1)
		other = func() error {
			ctx := WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, "FROM workspace_deletion_receipts") && f.db.queryPool(ctx, query) == f.db.DB {
					ready()
				}
			})
			// With a separate read pool the first writer connection is
			// requested immediately after the seed callback.
			created, err := f.view.CreateWorkspaceWith(ctx, "Concurrent", "concurrent-create", "us", func(*domain.Bootstrap) error {
				ready()
				return nil
			})
			if err == nil {
				key := created.Workspace.URLKey
				t.Cleanup(func() {
					cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					if err := f.view.DeleteWorkspace(cleanup, key); err != nil {
						t.Error(err)
					}
				})
			}
			return err
		}
	}
	done := make(chan error, 1)
	locked, started := false, false
	edit := WithSQLStatementObserver(ctx, func(query string) {
		if strings.HasPrefix(query, "SELECT id,data FROM issue_records") {
			locked = true
		}
		if locked && !started && strings.HasPrefix(query, "SELECT id FROM issue_records WHERE workspace_key=? AND parent_id") {
			started = true
			go func() { done <- other() }()
			select {
			case <-waiting:
			case <-ctx.Done():
				t.Error("workspace writer did not reach SQL")
			}
		}
	})
	got, err := f.update(edit, domain.IssueUpdateInput{StateID: &f.state.ID}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.State = f.state
		return nil
	})
	if !started {
		t.Fatalf("edit did not reach locked family read: %v", err)
	}
	otherErr := <-done
	if err != nil || otherErr != nil || ctx.Err() != nil || got.State.ID != f.state.ID {
		t.Fatalf("edit=%v workspace writer=%v deadline=%v state=%q", err, otherErr, ctx.Err(), got.State.ID)
	}
}

func TestIssueRowWriteReleasesInstalledSource(t *testing.T) {
	f := newIssueRowFixture(t)
	src, err := f.view.retainMetadataLogicalSource(f.ctx, f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	base := sourceRefs(src)
	title := "Attempt"
	refused := errors.New("edit refused")
	t.Run("begin", func(t *testing.T) {
		w, err := f.view.newIssueRowWrite(f.ctx, f.workspace, f.issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// BeginTx rejects a nested transaction on this database.
		ctx := context.WithValue(f.ctx, workspaceReadKey{}, workspaceRead{database: f.db})
		if err := w.apply(ctx, func() {}); err == nil || !strings.Contains(err.Error(), "inside a workspace read snapshot") || sourceRefs(src) != base {
			t.Fatalf("begin error=%v refs=%d, want %d", err, sourceRefs(src), base)
		}
	})
	for _, stage := range []string{"seed", "lock", "stamp", "callback", "fallback", "event", "commit", "retry"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			attempts, calls := 0, 0
			if stage == "fallback" {
				src.behind.Store(true)
				defer src.behind.Store(false)
			}
			if stage == "commit" {
				prior := f.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) { tx.writeErr = refused }})
				defer f.db.commitHooks.Store(prior)
			}
			input := domain.IssueUpdateInput{Title: &title}
			if stage == "seed" {
				// A state change still needs the family planning read.
				input.StateID = &f.state.ID
			}
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				seed := stage == "seed" && strings.HasPrefix(query, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?")
				lock := strings.HasPrefix(query, "SELECT id,data FROM issue_records")
				// Every attempt, including a retry with newly discovered
				// references, takes the target lock once.
				if seed || (stage != "seed" && lock) {
					attempts++
					if refs := sourceRefs(src); refs != base+1 {
						t.Errorf("attempt %d retained refs=%d, want %d", attempts, refs, base+1)
					}
				}
				if seed || stage == "lock" && lock ||
					stage == "stamp" && strings.Contains(query, "record_journal_coverage") && strings.Contains(query, "workspace_cache_revisions") ||
					stage == "event" && strings.Contains(query, "INSERT INTO domain_events(") {
					cancel()
				}
			})
			_, err := f.update(ctx, input, func(_ *domain.Bootstrap, issue *domain.Issue) error {
				calls++
				if stage == "retry" && calls == 1 {
					issue.State = f.state
					return nil
				}
				if stage == "event" || stage == "commit" {
					issue.Title = title
					return nil
				}
				return refused
			})
			want := context.Canceled
			if stage == "callback" || stage == "fallback" || stage == "retry" || stage == "commit" {
				want = refused
			}
			if !errors.Is(err, want) || attempts == 0 || stage == "retry" && attempts != 2 {
				t.Errorf("attempts=%d calls=%d err=%v, want %v", attempts, calls, err, want)
			}
			if refs := sourceRefs(src); refs != base {
				t.Fatalf("refs after error=%d, want %d", refs, base)
			}
		})
	}
}

func TestIssueRowWriteUnusableReferences(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	// Both IDs fit the issue columns but exceed the metadata key byte limit.
	label := domain.IssueLabel{ID: strings.Repeat("é", 96), Name: "Inline", Scope: f.teamA.ID}
	project := domain.Project{ID: strings.Repeat("界", 64), Name: "Inline", TeamIDs: []string{f.teamA.ID}}
	milestone := domain.ProjectMilestone{ID: "inline-milestone", ProjectID: project.ID, Name: "First"}
	project.Milestones = []domain.ProjectMilestone{milestone}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "inline references"), f.workspace, "test.inline_refs", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, label)
		data.Projects = append(data.Projects, project)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	issue := f.seedIssue(t, "inline-project", 9500, func(item *domain.Issue) {
		item.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
	})
	f.reloadView(t)
	clear := ""
	for _, tc := range []struct {
		name  string
		input domain.IssueUpdateInput
	}{
		{"label", domain.IssueUpdateInput{LabelIDs: &[]string{label.ID}}},
		{"milestone", domain.IssueUpdateInput{ProjectMilestoneID: &milestone.ID}},
		{"empty", domain.IssueUpdateInput{LabelIDs: &[]string{""}}},
		{"nul", domain.IssueUpdateInput{StateID: new("a\x00b")}},
		{"invalid", domain.IssueUpdateInput{TeamID: new("\xff")}},
		{"retry", domain.IssueUpdateInput{Title: new("Auto")}},
		{"clear", domain.IssueUpdateInput{ProjectID: &clear, CycleID: &clear}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var obs issueRowSQLObserver
			calls := 0
			got, err := f.view.UpdateIssueRecord(obs.observe(f.authCtx(t)), f.workspace, issue.ID, nil, IssueMutationScope{Payload: tc.input}, func(data *domain.Bootstrap, item *domain.Issue) error {
				calls++
				switch tc.name {
				case "milestone":
					item.ProjectMilestoneID = &milestone.ID
				case "clear":
					item.Project, item.CycleID = nil, nil
				default:
					item.Labels = []domain.IssueLabel{label}
				}
				return nil
			})
			counts := obs.snapshot()
			if tc.name == "clear" {
				if err != nil || got.Project != nil || got.CycleID != nil || counts.rootBody != 0 || counts.stampCoverage == 0 {
					t.Fatalf("clear: %v counts=%+v", err, counts)
				}
				return
			}
			wantCalls := 0
			if tc.name == "retry" {
				wantCalls = 1
			}
			if !errors.Is(err, ErrIssueWriteShape) || calls != wantCalls || counts.rootBody != 1 {
				t.Fatalf("got %v calls=%d counts=%+v, want ErrIssueWriteShape after %d callbacks", err, calls, counts, wantCalls)
			}
		})
	}
}

func TestIssueRowWriteProjectMilestones(t *testing.T) {
	db, _, ws := projectHistoryFixture(t)
	owner := db.data.Viewer
	_, token, err := db.createSession(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	f := issueRowCopyFixture{scaleFixture: db, workspace: ws, member: owner, token: token, teamA: db.data.Teams[0], stateA1: db.data.States[0]}
	for j, mode := range []string{"copy", "fallback", "old key"} {
		if mode == "old key" && db.dialect != "sqlite" {
			continue
		}
		fallback := mode != "copy"
		issue := f.seedIssue(t, fmt.Sprintf("milestone-%d", j), 9600+j, func(item *domain.Issue) {
			item.Project = &domain.ProjectSummary{ID: summaryProjectID}
		})
		f.reloadView(t)
		if fallback {
			f.view.metadataResidency.logical[ws].behind.Store(true)
		}
		ctx := f.authCtx(t)
		if mode == "old key" {
			// Workspaces from before the typed keys have them stored as bytes.
			// This is the last case, so the triggers may stay away.
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			dropHistoricalSQLiteMetadataTriggers(t, tx)
			if _, err := tx.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET record_key=CAST(record_key AS BLOB) WHERE workspace_key=? AND field='projects' AND record_key=?`, ws, summaryProjectID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		var obs issueRowSQLObserver
		input := domain.IssueUpdateInput{ProjectMilestoneID: new("summary-milestone")}
		got, err := f.view.UpdateIssueRecord(obs.observe(ctx), ws, issue.ID, nil, IssueMutationScope{Payload: input}, func(data *domain.Bootstrap, item *domain.Issue) error {
			for _, p := range data.Projects {
				if p.ID == summaryProjectID && len(p.Milestones) == 1 && p.Milestones[0].Name == "original" {
					item.ProjectMilestoneID = &p.Milestones[0].ID
					return nil
				}
			}
			return errors.New("missing project milestone")
		})
		if counts := obs.snapshot(); err != nil || optionalString(got.ProjectMilestoneID) != *input.ProjectMilestoneID || (counts.rootBody > 0) != fallback || counts.stampCoverage != 1 {
			t.Fatalf("%s counts=%+v: %v", mode, counts, err)
		}
	}
}

func TestIssueRowWriteRetainedGroups(t *testing.T) {
	for _, path := range []string{"copy", "fallback", "receipt"} {
		t.Run(path, func(t *testing.T) {
			f := newIssueRowFixture(t)
			// A full replacement also retires the incremental refresh base.
			forgetColdPublications(f.view.metadataResidency, f.workspace)
			charge := f.view.InstalledSourceChargeForTesting()
			if charge.Groups != 1 || charge.Sources != 1 {
				t.Fatalf("installed charge %+v", charge)
			}
			// Withdraw the view's reference after the edit retains its own.
			// Only the edit now accounts for groups above this baseline.
			base := charge.Process - charge.Charged
			check := func(stage string, want int64) {
				t.Helper()
				bytes := metadataLogicalDescriptorsUsed.Load() - base
				if groups := bytes / metadataLogicalDescriptorBytes; groups != want || want == 0 && bytes != 0 {
					t.Errorf("%s retained %d groups (%d bytes), want %d", stage, groups, bytes, want)
				}
			}
			if path == "fallback" {
				src, err := f.view.retainMetadataLogicalSource(f.ctx, f.workspace)
				if err != nil {
					t.Fatal(err)
				}
				src.behind.Store(true)
				src.Release()
			}
			withdrawn, loaded, called, committed := false, false, false, false
			ctx := WithSQLStatementObserver(f.ctx, func(query string) {
				if !withdrawn && strings.HasPrefix(query, "SELECT id,data FROM issue_records") {
					if err := f.view.WithdrawInstalledWorkspaceForTesting(f.workspace); err != nil {
						t.Fatal(err)
					}
					withdrawn = true
					check("target lock", 1)
				}
				if strings.Contains(query, "THEN data ELSE NULL END FROM workspace_states") {
					loaded = true
					check("before SQL inputs", 0)
				}
			})
			if path == "receipt" {
				ctx = WithChatMutationKey(ctx, "issue-row-receipt")
			}
			prior := f.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
				committed = true
				check("commit", 0)
			}})
			defer f.db.commitHooks.Store(prior)
			title := "Edited"
			_, err := f.update(ctx, domain.IssueUpdateInput{Title: &title}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
				called = true
				check("callback", 1)
				if path == "receipt" {
					return ErrNoMutation
				}
				issue.Title = title
				return nil
			})
			if err != nil || !withdrawn || loaded != (path == "fallback") || !called || !committed {
				t.Fatalf("withdrawn=%t loaded=%t called=%t committed=%t err=%v", withdrawn, loaded, called, committed, err)
			}
		})
	}
}

func TestIssueRowWriteSplitInvalidUTF8(t *testing.T) {
	f := newIssueRowFixture(t)
	// Exercise the relation lookup that compares user IDs directly.
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM metadata_catalog_collections WHERE workspace_key=? AND field='pushSubscriptions'", f.workspace); err != nil {
		t.Fatal(err)
	}
	var states, subscriptions, mentions, validated bool
	ctx := WithSQLStatementArgsObserverForTesting(f.ctx, func(query string, args []any) {
		switch {
		case strings.Contains(query, "field='states' AND COALESCE("):
			states = true
		case strings.HasPrefix(query, "SELECT record_key FROM workspace_metadata_records") && slices.Contains(args, any("pushSubscriptions")):
			subscriptions = true
		case strings.Contains(query, "field='users'") && slices.Contains(args, any("@name\uFFFD")):
			mentions = true
		default:
			return
		}
		for _, arg := range args {
			if value, ok := arg.(string); ok && !utf8.ValidString(value) {
				t.Errorf("invalid UTF-8 argument for %s", query)
			}
		}
	})
	input := domain.IssueUpdateInput{TeamID: new("\xff"), AssigneeID: new("\xfe"), Description: new("@name\xff")}
	_, err := f.update(ctx, input, func(data *domain.Bootstrap, _ *domain.Issue) error {
		validated = true
		if slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == *input.TeamID }) {
			t.Fatal("unexpected destination team")
		}
		return ErrInvalidValue
	})
	if !errors.Is(err, ErrInvalidValue) || !validated || !states || !subscriptions || !mentions {
		t.Fatalf("states=%t subscriptions=%t mentions=%t validated=%t err=%v", states, subscriptions, mentions, validated, err)
	}
}

func TestIssueRowWritePeerLoop(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "loop-target", 9301, nil)
	var event domain.DomainEvent
	f.view.SetWebhookSink(func(_ string, e domain.DomainEvent) { event = e })
	for _, trigger := range []string{"issue", "schedule"} {
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer loop"), f.workspace, "test.loop", "", nil, func(data *domain.Bootstrap) error {
			data.Webhooks, data.IntegrationConnections = nil, nil
			data.Loops = []domain.Loop{receiverLoop("only-loop", true)}
			data.Loops[0].TriggerType = trigger
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		event = domain.DomainEvent{}
		scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &trigger}}
		_, err := f.view.UpdateIssueRecord(f.authCtxLiveEpoch(t), f.workspace, issue.ID, nil, scope, func(_ *domain.Bootstrap, item *domain.Issue) error {
			item.Title = trigger
			return nil
		})
		if err != nil || event.AggregateID != issue.ID {
			t.Fatalf("%s: event=%q err=%v", trigger, event.AggregateID, err)
		}
		if trigger == "issue" {
			var before struct{ Title string }
			if err := json.Unmarshal(event.PreviousValues, &before); err != nil || before.Title != issue.Title {
				t.Fatalf("previous title %q: %v", before.Title, err)
			}
		} else if len(event.PreviousValues) != 0 {
			t.Fatal("scheduled loop requested previous values")
		}
	}
}
