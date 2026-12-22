package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitWindowRoute(t *testing.T) {
	bootstrapProjectionReadSetup(t)
	history := []domain.ProjectProgressHistoryPoint{{Date: time.Unix(86400, 0).UTC(), Value: 1}, {Date: time.Unix(172800, 0).UTC(), Value: 2}}
	p := domain.Project{ID: "window", Name: "window", ProgressHistory: history, IssueCountHistory: history}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	if batch, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || batch.completed != 1 {
		t.Fatalf("backfill %+v: %v", batch, err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	request := func(ctx context.Context, key *domain.APIKey) (domain.ProjectProgressHistory, error) {
		read, err := f.BeginProjectProgressRead(ctx, w.URLKey, f.data.Viewer.ID, key, p.ID, ProjectProgressWindow{Limit: 1})
		if err != nil {
			return domain.ProjectProgressHistory{}, err
		}
		defer read.Close()
		return read.History, nil
	}
	before, err := request(ctx, nil)
	if err != nil || len(before.ProgressHistory) != 1 || before.ProgressHistory[0].Value != 2 || before.Before == "" {
		t.Fatalf("expected paginated history %+v: %v", before, err)
	}
	enableSplitDetailForTest(t, f, p)
	queries := 0
	observe := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "workspace_content_records") && strings.Contains(q, "resource_id") {
			queries++
		}
	})
	after, err := request(observe, nil)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("changed progress %+v: %v", after, err)
	}
	if queries == 0 {
		t.Error("did not read independent history")
	}
	queries = 0
	denied := &domain.APIKey{ID: "limited", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{"other"}}
	if _, err := request(observe, denied); !errors.Is(err, ErrAuthForbidden) || queries != 0 {
		t.Fatalf("denied history queries=%d: %v", queries, err)
	}
	// Change the live epoch from another connection after the read
	// snapshot is pinned but before the authorized history is delivered.
	revoked := false
	revoke := WithSQLStatementObserver(ctx, func(q string) {
		if revoked || !strings.Contains(q, "workspace_content_records") || !strings.Contains(q, "resource_id") {
			return
		}
		revoked = true
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", w.ID); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := request(revoke, nil); !revoked || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("stale history delivered: revoked=%v err=%v", revoked, err)
	}
	tx := projectSplitTx(t, f)
	where, args := projectSplitProgressFilter(tx, w.URLKey, p.ID)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE "+where, args...); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := request(ctx, nil); !errors.Is(err, errProjectSplitProgress) {
		t.Errorf("missing history: %v", err)
	}
}

func TestProjectSplitWindowTeamIdentity(t *testing.T) {
	raw := []byte(`{"id":"p","teamIds":["restricted"],"teamIds":[]}`)
	if _, err := projectSplitBackfillFields(t.Context(), legacySessionJSONPart{input: strings.NewReader(string(raw)), size: int64(len(raw))}); err == nil {
		t.Fatal("duplicate team scope accepted for split verification")
	}
}
