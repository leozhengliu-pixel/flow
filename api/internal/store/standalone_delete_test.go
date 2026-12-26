package store

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStandaloneDocumentDelete(t *testing.T) {
	checkStandaloneWrite(t, 1, 0, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		const id = "document_standalone_delete"
		now := time.Now().UTC()
		projectLinkWrite(t, projectLinkCreate(f.view, f.ws, id, nil, now))
		view := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
		write := projectLinkDelete(view, f.ws, id, now.Add(time.Minute))
		if f.dialect != "sqlite" {
			return write
		}
		return func(ctx context.Context) error {
			var checks atomic.Int64
			err := write(WithSQLStatementObserver(ctx, func(query string) {
				observeSQLStatement(ctx, query)
				if strings.HasPrefix(query, sqliteDeleteRootCheck) {
					checks.Add(1)
				}
			}))
			if got := checks.Load(); got != 1 {
				t.Errorf("combined delete checks=%d want 1", got)
			}
			return err
		}
	})
}
