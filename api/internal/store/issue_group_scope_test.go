package store

import (
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// The member path combines team counters and shares from other teams. Compare
// it with the row query across overlapping grants, inherited shares and removal.
func TestMemberGroupSharedScope(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	issues := issueSearchProjectionIssues(f.data, 5)
	visible := issues[0].Team.ID
	private := domain.Team{ID: "groups-private", Key: "PVG", Private: true}
	for i := 1; i < len(issues); i++ {
		issues[i].Team = private
	}
	issues[2].ParentID = &issues[1].ID
	issues[3].ParentID = &issues[2].ID
	access := IssueRecordAccess{WorkspaceID: f.data.Workspace.ID, UserID: "groups-member", VisibleTeamIDs: []string{visible}}
	persist := func() {
		t.Helper()
		if err := f.ImportIssues(ctx, workspace, issues); err != nil {
			t.Fatal(err)
		}
	}
	check := func(stage string, wantPrivate int64) {
		t.Helper()
		for _, by := range []string{"none", "status", "priority"} {
			for _, teams := range [][]string{nil, {private.ID}, {visible}} {
				q := IssueRecordQuery{Workspace: workspace, GroupBy: by, Access: &access, TeamIDs: teams}
				want, err := f.flatIssueGroupsBySQL(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				got, handled, err := f.memberIssueGroupsFromStats(ctx, q)
				if err != nil || !handled || !slices.Equal(got, want) {
					t.Fatalf("%s %s %v got %v handled %v want %v err %v", stage, by, teams, got, handled, want, err)
				}
				if len(teams) == 1 && teams[0] == private.ID {
					var count int64
					for _, g := range got {
						count += g.Count
					}
					if count != wantPrivate {
						t.Fatalf("%s private count=%d want %d", stage, count, wantPrivate)
					}
				}
			}
		}
	}
	persist()
	check("no shares", 0)
	share := func(i int, subject, id string) {
		issues[i].Permissions = append(issues[i].Permissions, domain.IssuePermission{ID: issues[i].ID + "-" + subject, IssueID: issues[i].ID, SubjectType: subject, SubjectID: id, Role: "viewer"})
	}
	share(0, "user", access.UserID)
	share(1, "user", access.UserID)
	share(1, "team", visible)
	share(2, "user", access.UserID)
	share(4, "user", "another-viewer")
	for i := range issues {
		issues[i].Version++
	}
	persist()
	check("overlapping and inherited shares", 3)
	access.ArchivedTeamIDs = []string{private.ID}
	check("archived team", 0)
	access.ArchivedTeamIDs = nil
	for i := range issues {
		issues[i].Permissions = nil
		issues[i].Version++
	}
	persist()
	check("revoked", 0)
}

// The MySQL plan must start at the deduplicated grant set. With an empty
// grant set the lookup on i should never execute, even for a large workspace.
func TestMemberGroupEmptySharePlan(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL join order")
	}
	q := IssueRecordQuery{Workspace: f.data.Workspace.URLKey, GroupBy: "status", Access: &IssueRecordAccess{WorkspaceID: f.data.Workspace.ID, UserID: "empty-grants", VisibleTeamIDs: []string{f.data.Teams[0].ID}}}
	issues := issueSearchProjectionIssues(f.data, 32)
	for i := range issues {
		issues[i].Team = domain.Team{ID: "groups-hidden", Key: "HID", Private: true}
	}
	if err := f.ImportIssues(t.Context(), q.Workspace, issues); err != nil {
		t.Fatal(err)
	}
	var statement string
	var args []any
	observed := WithSQLStatementArgsObserverForTesting(t.Context(), func(sql string, values []any) {
		if strings.Contains(sql, "issue_scope_counts") {
			statement, args = sql, slices.Clone(values)
		}
	})
	if _, handled, err := f.memberIssueGroupsFromStats(observed, q); !handled || err != nil || statement == "" {
		t.Fatalf("missing member count statement, handled=%v err=%v", handled, err)
	}
	var plan string
	if err := f.db.QueryRowContext(t.Context(), "EXPLAIN ANALYZE "+statement, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(plan, "\n") {
		if strings.Contains(line, " on i using PRIMARY ") && strings.Contains(line, "never executed") {
			return
		}
	}
	t.Fatal("empty grant set did not skip the issue primary key lookup")
}
