package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWebhookScopeSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	const public, private, child = "hook-public", "hook-private", "hook-child"
	const denied = "Event involves a private team outside this webhook's scope"
	const unknown = "Could not determine the event's team scope"
	cold := WithMetadataFields(WithColdWork(ctx, "webhook scope fixture"), "teams", "teamSettings")
	if err := f.MutateWorkspace(cold, ws, "test.webhook_scope", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: public, Key: "HPUB"},
			domain.Team{ID: private, Key: "HPRV", Private: true}, domain.Team{ID: child, Key: "HSUB"})
		if data.TeamSettings == nil {
			data.TeamSettings = make(map[string]domain.TeamSettings)
		}
		data.TeamSettings[child] = domain.TeamSettings{TeamID: child, Access: "public", ParentTeamID: public}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	check := func(ids, selected []string, want string, keys ...string) {
		t.Helper()
		var reads []string
		observed := WithSQLStatementArgsObserverForTesting(ctx, func(_ string, args []any) {
			if len(args) != 2 || args[0] != ws {
				t.Fatal("unexpected team scope lookup")
			}
			reads = append(reads, args[1].(string))
		})
		got, err := f.WebhookTeamScopeRejection(observed, ws, ids, selected)
		if err != nil || got != want || !slices.Equal(reads, keys) {
			t.Fatalf("scope=%q err=%v reads=%v, want %q reads=%v", got, err, reads, want, keys)
		}
	}
	check([]string{public}, nil, "", public)
	check([]string{private}, nil, denied, private)
	check([]string{private}, []string{private}, "", private)
	check([]string{public, private}, nil, denied, public, private)
	check([]string{"missing"}, nil, unknown, "missing")

	// A child can move after the standalone lookup. The transaction must
	// start at the child again, even if the old parent is still public.
	checkParent := func(parent, want string) {
		t.Helper()
		check([]string{child}, nil, want, child, child, parent)
	}
	checkParent(public, "")
	if err := f.MutateWorkspace(cold, ws, "test.webhook_reparent", "", nil, func(data *domain.Bootstrap) error {
		settings := data.TeamSettings[child]
		settings.ParentTeamID = private
		data.TeamSettings[child] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkParent(private, denied)

	t.Run("bound_reader", func(t *testing.T) {
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: ws, reader: tx})
		if ok, err := f.WebhookTeamsArePublic(pinned, ws, []string{public}); err == nil || ok {
			t.Fatal("accepted a bound workspace reader")
		}
	})
	if f.dialect != "sqlite" {
		t.Run("short_pool_busy", func(t *testing.T) {
			pool := f.db.critical
			if pool == nil {
				t.Fatal("missing short read pool")
			}
			defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
			pool.SetMaxOpenConns(1)
			conn, err := pool.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			before := pool.Stats().WaitCount
			bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			ok, err := f.WebhookTeamsArePublic(bounded, ws, []string{public})
			if ok || !errors.Is(err, context.DeadlineExceeded) || pool.Stats().WaitCount != before+1 {
				t.Fatalf("expected one short read deadline, got public=%v err=%v", ok, err)
			}
		})
	}
}

// Count transaction boundaries too. SQLStatementObserver only sees the SELECT.
func TestWebhookRootTeamStatements(t *testing.T) {
	path := filepath.Join(t.TempDir(), "webhook.db")
	fixture, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	base := fixture.db.DB.Driver()
	if err := fixture.Close(); err != nil {
		t.Fatal(err)
	}
	var count atomic.Int64
	db := sql.OpenDB(sqlConnector{base, path, &count})
	defer db.Close()
	repo := &SQLiteStore{db: &sqlDatabase{DB: db, dialect: "sqlite"}, dialect: "sqlite"}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES('test','teams','root',0,'{}')`); err != nil {
		t.Fatal(err)
	}
	count.Store(0)
	public, err := repo.WebhookTeamsArePublic(t.Context(), "test", []string{"root"})
	if err != nil || !public || count.Load() != 1 {
		t.Fatalf("public=%t statements=%d, want 1: %v", public, count.Load(), err)
	}
}
