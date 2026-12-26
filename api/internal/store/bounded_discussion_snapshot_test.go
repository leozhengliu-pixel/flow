package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestIssueCommentCreationPolicySnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, user := f.data.Workspace.URLKey, f.data.Viewer.ID
	at := time.Now().UTC()
	issue := domain.Issue{ID: idgen.New("comment-test-"), Title: "Target", Version: 1, Number: 1, Identifier: "DISC-1", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
	if err := f.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	_, access, err := view.IssueQueryAccess(t.Context(), ws, user)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"normal", "selected", "empty", "borrowed-release", "stale-query"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			base := view.MetadataWorkUsedForTesting()
			query := IssueRecordQuery{Workspace: ws, Access: &access}
			var key *domain.APIKey
			var borrowed *sqlTx
			switch scenario {
			case "selected", "empty":
				query.AllowedTeamIDs = []string{}
				if scenario == "selected" {
					query.AllowedTeamIDs = append(query.AllowedTeamIDs, issue.Team.ID)
				}
				key = &domain.APIKey{TeamRestriction: "selected", TeamIDs: slices.Clone(query.AllowedTeamIDs)}
			case "borrowed-release":
				caller, found := f.WorkspaceMetadata(ws)
				if !found {
					t.Fatal("expected metadata")
				}
				caller.Releases = []domain.Release{{ID: "caller-release", IssueIDs: []string{issue.ID}}}
				query.ReleaseIDs = []string{caller.Releases[0].ID}
				tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				borrowed = tx
				ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: view.db, workspace: ws, reader: tx, metadata: caller})
			case "stale-query":
				stale := access
				stale.ArchivedTeamIDs = append(slices.Clone(access.ArchivedTeamIDs), issue.Team.ID)
				query.Access = &stale
			}
			var order []string
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				switch {
				case strings.Contains(query, "issue_authorization_headers"):
					order = append(order, "headers")
				case strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_id=? AND m.id=1"):
					order = append(order, "live")
				}
			})
			read, err := view.BeginIssueWriteAuthorizationRead(ctx, user, key, IssueWriteAuthorizationRequest{Query: query, IDs: []string{issue.ID}, CommentCreationIssueID: issue.ID})
			if read != nil {
				defer read.Close()
			}
			if scenario == "stale-query" {
				if read != nil || !errors.Is(err, ErrIssueAuthorizationPolicyChanged) || len(order) != 0 {
					t.Fatalf("expected a new visibility query before reading headers: %v %v", order, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"headers", "live"}
				if borrowed != nil {
					want = want[:1]
				}
				if !slices.Equal(order, want) {
					t.Fatalf("unexpected policy read order %v, want %v", order, want)
				}
				if found := slices.ContainsFunc(read.Data.Issues, func(value domain.Issue) bool { return value.ID == issue.ID }); found != (scenario != "empty") {
					t.Fatalf("unexpected issue visibility: %t", found)
				}
				read.Close()
				if borrowed != nil {
					var one int
					if err := borrowed.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
						t.Fatalf("borrowed transaction closed: %v", err)
					}
				}
			}
			if used := view.MetadataWorkUsedForTesting(); used != base {
				t.Fatalf("metadata work %d -> %d", base, used)
			}
		})
	}
}
