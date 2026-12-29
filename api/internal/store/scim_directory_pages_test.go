package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestSCIMDirectoryWritePages(t *testing.T) {
	for _, size := range []int{1000, 5000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws, key := WithColdWork(t.Context(), "directory sync fixture"), f.data.Workspace.ID, f.data.Workspace.URLKey
			const team = "directory-pages"
			createScopedTeam(t, f.SQLiteStore, key, team)
			group := parentFixtureGroup(t, f, team)
			f.SeedAgentBudgetMembersForTesting(t, key, ws, size)
			if _, err := f.db.ExecContext(ctx, "INSERT INTO auth_identities(id,user_id,provider,issuer,subject,identity_key,username,claims_json,created_at,last_login_at) SELECT user_id,user_id,'scim',workspace_id,user_id,user_id,user_id,'{}',joined_at,joined_at FROM workspace_memberships WHERE workspace_id=? AND user_id<>?", ws, f.data.Viewer.ID); err != nil {
				t.Fatal(err)
			}
			users, err := queryStrings(ctx, f.db, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id<>? ORDER BY user_id", ws, f.data.Viewer.ID)
			if err != nil || len(users) != size {
				t.Fatalf("members %d: %v", len(users), err)
			}
			pages := size / 500
			var adds, drops, reads, inserts, links, commits, dirty, allocations, heads int
			cleanup := false
			observed := WithSQLStatementObserver(ctx, func(q string) {
				switch {
				case strings.HasPrefix(q, "INSERT INTO scim_group_memberships"):
					adds++
				case strings.HasPrefix(q, "DELETE FROM scim_group_memberships"):
					drops++
				case strings.Contains(q, "FROM issue_records WHERE workspace_key=") && strings.Contains(q, "assignee_id"), strings.Contains(q, "FROM issue_subscriber_records"):
					cleanup = true
					reads++
				case strings.HasPrefix(q, "UPDATE workspace_event_seq SET head=") && f.dialect == "sqlite":
					allocations++
				case strings.HasPrefix(q, "SELECT head FROM workspace_event_seq") && f.dialect == "sqlite":
					heads++
				case strings.HasPrefix(q, "INSERT INTO domain_events("):
					inserts++
				case strings.HasPrefix(q, "INSERT INTO record_journal_events("):
					links++
				case strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty"):
					dirty++
				}
			})
			edit := func(ids []string) {
				t.Helper()
				_, changes, err := f.EditSCIMGroup(observed, ws, group, SCIMGroupMemberEdit{Replace: true, Add: ids})
				if err != nil || len(ids) > 0 && !slices.Equal(changes.Added, users) || len(ids) == 0 && !slices.Equal(changes.Removed, users) {
					t.Fatalf("added %d, removed %d: %v", len(changes.Added), len(changes.Removed), err)
				}
			}
			edit(append(slices.Clone(users), users[0]))
			if changes, err := f.SyncSCIMGroupTeamChanges(ctx, ws, group, team); err != nil || len(changes) != size {
				t.Fatalf("added %d: %v", len(changes), err)
			}
			edit(nil)
			if adds != pages || drops != pages {
				t.Errorf("group writes +%d -%d, want %d each", adds, drops, pages)
			}
			f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				if cleanup && tx.journalToken != "" {
					commits++
				}
			}})
			defer f.db.commitHooks.Store(nil)
			changes, err := f.SyncSCIMGroupTeamChanges(observed, ws, group, team)
			if err != nil || len(changes) != size {
				t.Fatalf("removed %d: %v", len(changes), err)
			}
			if reads != 2*pages || inserts != pages || commits != pages || links != pages {
				t.Errorf("%d pages: reads %d, event inserts %d, cleanup commits %d, journal links %d", pages, reads, inserts, commits, links)
			}
			if f.dialect == "sqlite" && (allocations != pages || heads != pages) {
				t.Errorf("%d pages: %d cursor allocations and %d reads", pages, allocations, heads)
			}
			if dirty != (size+127)/128 {
				t.Errorf("dirty deletes %d, want one per 128 keys", dirty)
			}
			var count, numbered, linked int
			err = f.db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(e.seq),COUNT(j.journal_id) FROM domain_events e LEFT JOIN record_journal_events j ON j.event_id="+recordJournalIdentitySQL(f.dialect, "e.id")+" WHERE e.workspace_id=? AND e.event_type='team_member.cleaned_up'", ws).Scan(&count, &numbered, &linked)
			if err != nil || count != size || numbered != size || linked != size {
				t.Fatalf("events %d, numbered %d, linked %d: %v", count, numbered, linked, err)
			}
			f.db.commitHooks.Store(nil)
			if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, users[2:4]); err != nil {
				t.Fatal(err)
			}
			if _, err := f.PatchSCIMGroupMembers(ctx, ws, group, []string{users[0], "missing"}, nil); !errors.Is(err, ErrSCIMMemberNotFound) {
				t.Fatalf("unknown addition: %v", err)
			}
			// After locking, the lowest changed ID selects the first operation.
			// Each operation writes one page in key order for this edit.
			type membershipPage struct {
				operation string
				ids       []string
			}
			var writes []membershipPage
			mixed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				var page membershipPage
				switch {
				case strings.HasPrefix(q, "INSERT INTO scim_group_memberships"):
					page.operation = "add"
					args = args[3:]
				case strings.HasPrefix(q, "DELETE FROM scim_group_memberships"):
					page.operation = "remove"
					args = args[2:]
				default:
					return
				}
				for _, arg := range args {
					page.ids = append(page.ids, arg.(string))
				}
				writes = append(writes, page)
			})
			_, diff, err := f.EditSCIMGroup(mixed, ws, group, SCIMGroupMemberEdit{
				Add:    []string{users[5], users[4], users[1], users[0], users[0]},
				Remove: []string{"missing", users[3], users[2], users[3]},
			})
			added, removed := []string{users[0], users[1], users[4], users[5]}, users[2:4]
			want := []membershipPage{{"add", added}, {"remove", removed}}
			if err != nil || !reflect.DeepEqual(writes, want) || !slices.Equal(diff.Removed, removed) || !slices.Equal(diff.Added, added) {
				t.Fatalf("mixed writes %v, want %v: %+v %v", writes, want, diff, err)
			}
		})
	}
}

// Preserve the individual insert and delivery path as the reference for
// people without issues. It does not use the page writer.
func (f removalCleanupFixture) recordIndividualCleanup(t *testing.T, ctx context.Context, user string) {
	t.Helper()
	key := f.data.Workspace.URLKey
	raw, err := json.Marshal(map[string]string{"userId": user})
	if err != nil {
		t.Fatal(err)
	}
	f.repo.mu.RLock()
	data := f.repo.workspaces[key]
	entity := teamMutationEntity(&data, f.team, len(data.Teams))
	f.repo.mu.RUnlock()
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: "team_member.cleaned_up", AggregateID: f.team, Payload: raw, CreatedAt: time.Now().UTC()}
	tx, err := f.repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: f.team, Payload: raw, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: f.data.Workspace.ID}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.repo.publishMutation(ctx, key, event, enrichRealtimePayload(raw, entity, event.Type))
}

// Compare a mixed removal with cleaning up the same people individually.
// IDs and timestamps vary between runs but must agree across deliveries.
func TestSCIMDirectoryCleanupEvents(t *testing.T) {
	owned := journalScaleDatabase(t)
	f := newRemovalCleanupFixtureIn(t, owned.SQLiteStore, owned.data, 5, 1)
	key, ws := f.data.Workspace.URLKey, f.data.Workspace.ID
	ctx := ContextWithRealtimeClient(ContextWithActor(WithColdWork(t.Context(), "directory cleanup"), f.data.Viewer), "directory")
	people := f.people[:4]
	if changes, err := f.sync(t, ctx, people...); err != nil || len(changes) != 1 {
		t.Fatalf("early departure: %v %v", changes, err)
	}
	for _, user := range []string{people[0], people[2]} {
		if err := f.repo.cleanupTeamMemberData(ctx, key, f.team, user); err != nil {
			t.Fatal(err)
		}
	}
	f.refuse(t, f.issues[people[1]][0])
	type delivery struct {
		stored ChangeRecord
		hook   domain.DomainEvent
		live   domain.RealtimeEvent
	}
	capture := func(run func()) map[string][]delivery {
		t.Helper()
		head, err := f.repo.WorkspaceChangeHead(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		var hooks []domain.DomainEvent
		var live []domain.RealtimeEvent
		f.repo.SetWebhookSink(func(k string, event domain.DomainEvent) {
			if k != key {
				t.Errorf("webhook workspace %s", k)
			}
			hooks = append(hooks, event)
		})
		f.repo.SetRealtimeSink(func(k string, event domain.RealtimeEvent) {
			if k != key {
				t.Errorf("realtime workspace %s", k)
			}
			live = append(live, event)
		})
		defer f.repo.SetWebhookSink(nil)
		defer f.repo.SetRealtimeSink(nil)
		run()
		page, err := f.repo.WorkspaceChanges(ctx, ws, head, 10)
		if err != nil || len(page.Records) != 3 || len(hooks) != 3 || len(live) != 3 {
			t.Fatalf("stored %d, webhook %d, realtime %d: %v", len(page.Records), len(hooks), len(live), err)
		}
		out := map[string][]delivery{}
		for i, r := range page.Records {
			h, l := hooks[i], live[i]
			if r.Seq != head+int64(i)+1 || r.Event.ID == "" || r.Event.ID != h.ID || h.ID != l.ID || !h.CreatedAt.Equal(l.CreatedAt) || r.ActorID != f.data.Viewer.ID || h.Type != "team_member.cleaned_up" {
				t.Fatalf("inconsistent delivery at %d", i)
			}
			var p struct {
				User string `json:"userId"`
			}
			if err := json.Unmarshal(r.Event.Payload, &p); err != nil {
				t.Fatal(err)
			}
			r.Seq, r.Event.ID, h.ID, l.ID = 0, "", "", ""
			r.Event.CreatedAt, h.CreatedAt, l.CreatedAt = time.Time{}, time.Time{}, time.Time{}
			out[p.User] = append(out[p.User], delivery{r, h, l})
		}
		return out
	}
	want := capture(func() {
		for _, user := range people {
			if user == people[0] || user == people[2] {
				f.recordIndividualCleanup(t, ctx, user)
				continue
			}
			if err := f.repo.cleanupTeamMemberData(ctx, key, f.team, user); (err != nil) != (user == people[1]) {
				t.Fatalf("individual cleanup %s: %v", user, err)
			}
		}
	})
	user := people[3]
	if err := f.repo.MutateWorkspace(ctx, key, "test.restore", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Issues {
			if data.Issues[i].ID == f.issues[user][0] {
				data.Issues[i].Assignee = &domain.User{ID: user}
				data.Issues[i].SubscriberIDs = []string{user}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if f.holds(t, user) != 1 {
		t.Fatal("missing restored issue")
	}
	got := capture(func() {
		changes, err := f.sync(t, ctx)
		if len(changes) != 4 || err == nil || !strings.Contains(err.Error(), "refused update") {
			t.Fatalf("mixed removal: %+v %v", changes, err)
		}
	})
	if !reflect.DeepEqual(got, want) || f.holds(t, user) != 0 || f.holds(t, people[1]) != 1 {
		t.Fatalf("mixed deliveries %+v, want %+v", got, want)
	}
}

func TestSCIMDirectoryCleanupCancellation(t *testing.T) {
	owned := journalScaleDatabase(t)
	f := newRemovalCleanupFixtureIn(t, owned.SQLiteStore, owned.data, 3, 1)
	key := f.data.Workspace.URLKey
	for _, tc := range []struct {
		stage          string
		reads, inserts int
	}{
		{"before lookup", 0, 0},
		{"lookup", 1, 0},
		{"issue", 1, 1},
		{"events", 0, 1},
		{"individual event", 0, 2},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(WithColdWork(t.Context(), "directory cleanup"))
			defer cancel()
			reads, inserts := 0, 0
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				switch {
				case strings.HasPrefix(q, "SELECT id,assignee_id FROM issue_records"):
					reads++
					if tc.stage == "lookup" {
						cancel()
					}
				case strings.HasPrefix(q, "INSERT INTO domain_events("):
					inserts++
					if inserts == tc.inserts {
						cancel()
					}
				}
			})
			var err error
			switch tc.stage {
			case "before lookup", "lookup", "issue":
				if tc.stage == "before lookup" {
					cancel()
				}
				// Queue an empty member before the first issue cleanup.
				users := append([]string{"without-issues"}, f.people...)
				err = f.repo.cleanupTeamMemberData(ctx, key, f.team, users...)
			default:
				if tc.stage == "individual event" {
					f.repo.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
						if inserts == 1 {
							tx.writeErr = errors.New("refused event page")
						}
					}})
					defer f.repo.db.commitHooks.Store(nil)
				}
				err = f.repo.recordMetadataEvent(ctx, key, "team_member.cleaned_up", f.team, f.people)
			}
			if reads != tc.reads || inserts != tc.inserts {
				t.Errorf("lookups %d, event inserts %d, want %d and %d", reads, inserts, tc.reads, tc.inserts)
			}
			// BeginTx on a canceled context fails before the SQL observer
			// sees a statement. Each repeated attempt adds another error.
			if ctx.Err() == nil || !errors.Is(err, context.Canceled) || err.Error() != context.Canceled.Error() {
				t.Fatalf("want one cancellation, got %v", err)
			}
		})
	}
}

func TestSCIMDirectoryEventRollback(t *testing.T) {
	owned := journalScaleDatabase(t)
	f := newRemovalCleanupFixtureIn(t, owned.SQLiteStore, owned.data, 3, 0)
	refused := errors.New("refused cleanup event")
	reject := false
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if strings.HasPrefix(q, "INSERT INTO domain_events(") {
			for _, arg := range args {
				if raw, ok := arg.([]byte); ok && strings.Contains(string(raw), f.people[1]) {
					reject = true
				}
			}
		}
	})
	f.repo.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if reject {
			tx.writeErr = refused
			reject = false
		}
	}})
	defer f.repo.db.commitHooks.Store(nil)
	var published []string
	f.repo.SetWebhookSink(func(_ string, e domain.DomainEvent) { published = append(published, string(e.Payload)) })
	defer f.repo.SetWebhookSink(nil)
	changes, err := f.sync(t, ctx)
	want := []string{`{"userId":"` + f.people[0] + `"}`, `{"userId":"` + f.people[2] + `"}`}
	if !errors.Is(err, refused) || len(changes) != 3 || !slices.Equal(published, want) {
		t.Fatalf("changes %d, published %v: %v", len(changes), published, err)
	}
	stored, err := queryStrings(t.Context(), f.repo.db, "SELECT payload FROM domain_events WHERE workspace_id=? AND event_type='team_member.cleaned_up' ORDER BY seq", f.data.Workspace.ID)
	if err != nil || !slices.Equal(stored, want) {
		t.Fatalf("stored cleanup events %v: %v", stored, err)
	}
}

func TestSCIMDirectoryEventUnconfirmedCommit(t *testing.T) {
	owned := journalScaleDatabase(t)
	f := newRemovalCleanupFixtureIn(t, owned.SQLiteStore, owned.data, 3, 0)
	lost := sql.OpenDB(commitErrorConnector{failure: io.ErrUnexpectedEOF})
	defer lost.Close()
	reply, err := lost.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Rollback()

	inserts, published := 0, 0
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "INSERT INTO domain_events(") {
			inserts++
		}
	})
	var page *sqlTx
	f.repo.db.commitHooks.Store(&commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if tx.context().Value(sqlStatementObserverKey{}) != nil && inserts == 1 && page == nil {
				page = tx
				// Request the hook after the final statements of this page.
				tx.captureMetadataCommitStamp(f.data.Workspace.URLKey)
			}
		},
		afterMetadataStamps: func(tx *sqlTx) {
			if tx.context().Value(sqlStatementObserverKey{}) != nil && tx == page {
				// Commit the real rows, then give the store a lost COMMIT reply.
				if err := tx.Tx.Commit(); err != nil {
					t.Fatal(err)
				}
				tx.Tx = reply
			}
		},
	})
	defer f.repo.db.commitHooks.Store(nil)
	f.repo.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
	defer f.repo.SetWebhookSink(nil)
	changes, err := f.sync(t, ctx)
	if page == nil || !page.commitStarted || !errors.Is(err, io.ErrUnexpectedEOF) || len(changes) != len(f.people) {
		t.Fatalf("unconfirmed cleanup commit: %d changes, %v", len(changes), err)
	}
	if inserts != 1 || published != 0 {
		t.Errorf("event inserts %d, published %d, want one insert and no publication", inserts, published)
	}
	// Post-commit numbering may still be pending.
	stored, err := queryStrings(t.Context(), f.repo.db, "SELECT payload FROM domain_events WHERE workspace_id=? AND event_type='team_member.cleaned_up'", f.data.Workspace.ID)
	slices.Sort(stored)
	var want []string
	for _, user := range f.people {
		want = append(want, `{"userId":"`+user+`"}`)
	}
	if err != nil || !slices.Equal(stored, want) {
		t.Fatalf("stored cleanup events %v, want %v: %v", stored, want, err)
	}
}

// The first page includes the workspace marker. A key inserted between two
// selected IDs belongs to a later pass, even if it sorts before the marker.
func TestSCIMDirectoryJournalKeys(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	var tx *sqlTx
	put := func(id, source string) {
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,'@authz',?,?)", tx.journalToken, key, id, source); err != nil {
			t.Fatal(err)
		}
	}
	deletes := 0
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty") {
			deletes++
			if deletes == 1 {
				put("middle", "team_memberships")
			}
		}
	})
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.beginRecordJournal(ctx); err != nil {
		t.Fatal(err)
	}
	put("first", "workspace_memberships")
	put("root", "workspace_states")
	put("tail", "team_memberships")
	if err := tx.flushRecordJournalRows(); err != nil {
		t.Fatal(err)
	}
	if deletes != 2 || !tx.cacheRevisions[cacheRevisionKey{key, cacheKindMetadata}] {
		t.Fatalf("deletes %d, revisions %v", deletes, tx.cacheRevisions)
	}
}

func TestSCIMDirectoryCleanupInterrupted(t *testing.T) {
	for _, mode := range []string{"cancelable", "detached"} {
		t.Run(mode, func(t *testing.T) {
			owned := journalScaleDatabase(t)
			f := newRemovalCleanupFixtureIn(t, owned.SQLiteStore, owned.data, 3, 0)
			request, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := request
			wantEvents := 0
			if mode == "detached" {
				ctx = context.WithoutCancel(request)
				wantEvents = len(f.people)
			}
			inserts := 0
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "INSERT INTO domain_events(") {
					inserts++
					cancel()
				}
			})
			changes, err := f.sync(t, ctx)
			if request.Err() == nil || inserts != 1 || len(changes) != len(f.people) || !errors.Is(err, ctx.Err()) {
				t.Fatalf("interruption: %d inserts, changes %v, error %v, want %v", inserts, changes, err, ctx.Err())
			}
			if changes, err := f.sync(t, t.Context()); err != nil || len(changes) != 0 {
				t.Fatalf("repeated removal: %v %v", changes, err)
			}
			var count int
			if err := f.repo.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team_member.cleaned_up'", f.data.Workspace.ID).Scan(&count); err != nil || count != wantEvents {
				t.Fatalf("cleanup events %d, want %d: %v", count, wantEvents, err)
			}
		})
	}
}
