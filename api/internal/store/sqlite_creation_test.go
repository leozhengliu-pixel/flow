package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A busy first attempt reads the preimage. While the other connection
// still owns the writer, no promotion retry should reach that read.
func checkSQLiteCreationBusy(t *testing.T, db *sqlDatabase, ctx context.Context, prefix string, create func(context.Context) error) {
	t.Helper()
	db.SetMaxOpenConns(2)
	other, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback()
	if _, err := other.ExecContext(ctx, "UPDATE file_uploads SET status=status WHERE id='unused'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	reads := 0
	err = create(WithSQLStatementObserver(ctx, func(query string) {
		if strings.HasPrefix(query, prefix) {
			reads++
		}
	}))
	if reads != 1 || !sqliteBusy(err) || !errors.Is(err, ErrDatabaseWriteBusy) || MayHaveCommitted(err) {
		t.Fatalf("preimage reads=%d, write result=%v", reads, err)
	}
}

func TestSQLiteCreationBusy(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite writer promotion")
	}
	t.Run("issue", func(t *testing.T) {
		p := newIssueCreateFixture(t)
		ctx := WithIssueCreationKey(ContextWithActor(t.Context(), p.data.Viewer), "issue_new")
		checkSQLiteCreationBusy(t, p.store.db, ctx, "SELECT id FROM issue_records WHERE workspace_key=? AND (", func(ctx context.Context) error {
			_, err := p.create(ctx, nil)
			return err
		})
	})
	t.Run("comment", func(t *testing.T) {
		f := newDiscussionWriteFixture(t)
		issue := f.issues[0]
		issue.ID, issue.Number, issue.Identifier = idgen.New("issue_"), 3, "DISC-3"
		issue.SubscriberIDs = []string{f.actor.ID}
		if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{issue}); err != nil {
			t.Fatal(err)
		}
		input := domain.CommentCreateInput{Body: "Comment"}
		ctx := f.native(t, ContextWithActor(scaleResourceOutputContext(t), f.actor), issue.ID, input, nil)
		checkSQLiteCreationBusy(t, f.db, ctx, "SELECT active FROM auth_users WHERE id=?", func(ctx context.Context) error {
			id := issue.ID + "-new"
			return f.view.MutateIssueCommentCreation(ctx, f.ws, issue.ID, input, map[string]string{"body": input.Body, "commentId": id}, func(data *domain.Bootstrap) error {
				data.Comments[issue.ID] = []domain.Comment{{ID: id, Version: 1, Body: input.Body, User: data.Viewer, CreatedAt: f.at}}
				f.activity(data, data.Issues[0], "comment.created", id, f.at)
				return nil
			})
		})
	})
}
