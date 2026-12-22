package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueDetailSnapshotLookup(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	now := time.Now().UTC()
	visible := domain.Issue{
		ID: "detail-target", Identifier: "DETAIL-1", Number: 1, Version: 1,
		PreviousIdentifiers: []string{"OLD-1", "OLD-2", "DETAIL-2"},
		Team:                f.data.Teams[0], Creator: f.data.Viewer, Description: "complete body",
		CreatedAt: now, UpdatedAt: now,
	}
	// Both the private ID and its current identifier shadow visible aliases.
	hidden := domain.Issue{
		ID: "OLD-2", Identifier: "DETAIL-2", Number: 2, Version: 1,
		Team: domain.Team{ID: "detail-secret"}, CreatedAt: now, UpdatedAt: now,
	}
	if err := f.ImportIssues(ctx, ws, []domain.Issue{visible, hidden}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	query := IssueRecordQuery{Workspace: ws, Access: &IssueRecordAccess{
		UserID: "detail-reader", WorkspaceID: f.data.Workspace.ID, VisibleTeamIDs: []string{visible.Team.ID},
	}}
	check := func(t *testing.T, ctx context.Context, q IssueRecordQuery, ref string, allowed bool, wantProbes int) {
		t.Helper()
		var probes int
		traced := WithSQLStatementObserver(ctx, func(statement string) {
			if strings.HasPrefix(statement, "SELECT id FROM issue_records WHERE workspace_key=? AND id=?") {
				probes++
			}
		})
		got, err := view.AuthorizedIssueRecord(traced, q, ref)
		if allowed {
			if err != nil || got.ID != visible.ID || got.Description != visible.Description {
				t.Fatalf("detail id=%q body=%q err=%v", got.ID, got.Description, err)
			}
		} else if !errors.Is(err, sql.ErrNoRows) || got.ID != "" {
			t.Fatalf("denied detail id=%q err=%v", got.ID, err)
		}
		if wantProbes >= 0 && probes != wantProbes {
			t.Fatalf("ID probes=%d want=%d", probes, wantProbes)
		}
	}
	// Run live reads before pinning the only connection on SQLite.
	t.Run("unbound", func(t *testing.T) {
		check(t, ctx, query, visible.ID, true, 1)
	})
	read, err := view.BeginIssueReadSnapshot(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	pinned := read.Context()
	held := pinned.Value(workspaceReadKey{}).(workspaceRead)
	held.workspace = ws + "-other"
	replaced := context.WithValue(pinned, workspaceReadKey{}, held)
	foreign, restricted := query, query
	foreign.Workspace = held.workspace
	restricted.AllowedTeamIDs = []string{}
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		query      IssueRecordQuery
		ref        string
		visible    bool
		wantProbes int // -1 checks the result only
	}{
		{"canonical ID", pinned, query, visible.ID, true, 0},
		{"current identifier", pinned, query, "detail-1", true, -1},
		{"old alias", pinned, query, "old-1", true, -1},
		{"hidden ID shadows alias", pinned, query, hidden.ID, false, -1},
		{"hidden identifier shadows alias", pinned, query, hidden.Identifier, false, -1},
		{"empty team scope", pinned, restricted, visible.ID, false, -1},
		{"other workspace", pinned, foreign, visible.ID, false, 1},
		{"replaced workspace reader", replaced, query, visible.ID, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, tc.ctx, tc.query, tc.ref, tc.visible, tc.wantProbes)
		})
	}
}
