package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestPointProjectResourceTeamAuthority(t *testing.T) {
	for _, mode := range []string{"role", "team", "run role", "run team"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace := coldIncrementalFixture(t)
			const id = "ci-project-05"
			const team = "resource-public"
			actor := f.data.Viewer
			ctx := t.Context()
			mode, run := strings.CutPrefix(mode, "run ")
			if run {
				actor.Via = &domain.ActorBot{Type: domain.ActorBotTypeAgent, Name: "Flow"}
				ctx = WithProjectResourceRunScope(ctx, domain.APIKey{Scopes: []string{"read", "write"}}, actor.ID)
			}
			ctx = ContextWithActor(ctx, actor)
			tx := beginFenceTx(t, f.SQLiteStore)
			journalScalePut(t, tx, workspace, "teams", team, domain.Team{ID: team, Name: "Public", Key: "PUB"})
			journalScalePut(t, tx, workspace, "teamSettings", team, domain.TeamSettings{TeamID: team, Access: "public"})
			journalScalePut(t, tx, workspace, "projects", id, domain.Project{ID: id, TeamIDs: []string{team}})
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			var callbacks, events int
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
			err := pointProjectAdd(ctx, view, workspace, id, "not-visible", func() error {
				callbacks++
				if callbacks != 1 {
					t.Fatal("reran resource callback after losing access")
				}
				tx := beginFenceTx(t, f.SQLiteStore)
				if mode == "role" {
					if _, err := tx.ExecContext(ctx, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
						return err
					}
				} else {
					journalScalePut(t, tx, workspace, "teamSettings", team, domain.TeamSettings{TeamID: team, Access: "private"})
				}
				return tx.Commit()
			})
			if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
			}
			requirePointResources(t, documentPointStoredProject(t, f, id))
		})
	}
}

// An application or delegated identity alone is not a credential, with or
// without audit details in the request.
func TestPointProjectWriteRequiresCredential(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	for name, mark := range map[string]func(*domain.User){
		"application": func(u *domain.User) { u.App = true },
		"delegated":   func(u *domain.User) { u.Via = &domain.ActorBot{Type: domain.ActorBotTypeAgent, Name: "Flow"} },
		"OAuth":       func(u *domain.User) { u.OAuthClientID = "client-0" },
	} {
		actor := f.data.Viewer
		mark(&actor)
		bare := ContextWithActor(t.Context(), actor)
		for audit, ctx := range map[string]context.Context{
			"no audit": bare,
			"audit":    WithAuditRequest(bare, AuditRequest{ActorType: AuditActorUser, ActorID: actor.ID, UserID: actor.ID}),
		} {
			t.Run(name+"/"+audit, func(t *testing.T) {
				refuse := func() error {
					t.Error("ran the callback without a credential")
					return nil
				}
				if err := pointProjectAdd(ctx, view, workspace, id, "denied", refuse); !errors.Is(err, ErrAuthForbidden) {
					t.Errorf("add: %v", err)
				}
				if err := pointProjectCreate(ctx, view, workspace, "denied-project", func(float64) error { return refuse() }); !errors.Is(err, ErrAuthForbidden) {
					t.Errorf("create: %v", err)
				}
			})
		}
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

func TestPointProjectResourceRequiresVersion(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	predicate, args := recordFencePredicate(workspace, []RecordKey{{"projects", id}}, f.dialect == "sqlite")
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM record_versions WHERE "+predicate, args...); err != nil {
		t.Fatal(err)
	}
	if err := pointProjectAdd(t.Context(), view, workspace, id, "denied", func() error {
		t.Fatal("unversioned canonical record reached callback")
		return nil
	}); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("missing version: %v", err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

func TestPointProjectResourceInitialEpoch(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	if err := pointProjectAdd(ctx, view, workspace, id, "allowed", nil); err != nil {
		t.Fatal(err)
	}
	var epoch int64
	if err := f.db.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID).Scan(&epoch); err != nil || epoch != 0 {
		t.Fatalf("initial epoch=%d err=%v", epoch, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id), "allowed")
}

func TestPointProjectResourceKeyRevoked(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	key := domain.APIKey{ID: "resource-key", CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: "test-hash", Scopes: []string{"write"}}
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	ctx = WithProjectResourceCredential(ctx, key, func(*domain.Bootstrap, string, []string) bool { return true })
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err := pointProjectAdd(ctx, view, workspace, id, "revoked", func() error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("replayed callback with revoked credential")
		}
		at := time.Now().UTC()
		key.RevokedAt = &at
		tx := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
		return tx.Commit()
	})
	if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

// A run started by a request with a stored key writes only where both the key
// and the run allow it. An application run also names the person it acts for.
func TestPointProjectRunLimits(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	const first, second = "run-team-a", "run-team-b"
	projects := map[string]string{first: "ci-project-05", second: "ci-project-06"}
	keys := map[string]domain.APIKey{}
	tx := beginFenceTx(t, f.SQLiteStore)
	for i, team := range []string{first, second} {
		journalScalePut(t, tx, workspace, "teams", team, domain.Team{ID: team, Name: team, Key: []string{"RNA", "RNB"}[i]})
		journalScalePut(t, tx, workspace, "teamSettings", team, domain.TeamSettings{TeamID: team, Access: "public"})
		journalScalePut(t, tx, workspace, "projects", projects[team], domain.Project{ID: projects[team], TeamIDs: []string{team}})
	}
	for name, teams := range map[string][]string{"both": {first, second}, "first": {first}} {
		key := domain.APIKey{ID: "run-key-" + name, CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: "hash-" + name, Scopes: []string{"write"}, TeamRestriction: "selected", TeamIDs: teams}
		keys[name] = key
		journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	var events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	const eventCount = "SELECT COUNT(*) FROM domain_events WHERE aggregate_id IN (?,?)"
	count := func(t *testing.T, query string, args ...any) (n int) {
		t.Helper()
		if err := f.db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	person, application := f.data.Viewer, f.data.Viewer
	application.App = true
	limit := func(teams ...string) domain.APIKey {
		return domain.APIKey{Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: teams}
	}
	for i, item := range []struct {
		name, key, team string
		actor           domain.User
		run             domain.APIKey
		requester       string
		allowed         bool
	}{
		{"run narrower than its key", "both", second, person, limit(first), person.ID, false},
		{"run without a team", "both", second, person, limit(), person.ID, false},
		{"key narrower than its run", "first", second, person, limit(first, second), person.ID, false},
		{"key narrower than an open run", "first", second, person, domain.APIKey{Scopes: []string{"write"}}, person.ID, false},
		{"both allow the team", "both", second, person, limit(second), person.ID, true},
		{"both allow the first team", "first", first, person, limit(first, second), person.ID, true},
		{"requester is no member", "both", first, person, limit(first), "unknown-person", false},
		{"application without a person", "", first, application, limit(first), "", false},
		{"application for itself", "", first, application, limit(first), application.ID, false},
		{"application for an application", "", first, application, limit(first), "app_other", false},
	} {
		t.Run(item.name, func(t *testing.T) {
			ctx := WithProjectResourceRunScope(ContextWithActor(t.Context(), item.actor), item.run, item.requester)
			if item.key != "" {
				ctx = WithProjectResourceCredential(ctx, keys[item.key], func(*domain.Bootstrap, string, []string) bool { return true })
			}
			before := documentPointStoredProject(t, f, projects[item.team])
			created, link := fmt.Sprintf("run-project-%d", i), fmt.Sprintf("run-link-%d", i)
			callbacks, recorded := 0, count(t, eventCount, projects[item.team], created)
			events = 0
			addErr := pointProjectAdd(ctx, view, workspace, projects[item.team], link, func() error { callbacks++; return nil })
			createErr := view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{TeamIDs: []string{item.team}}, func(data *domain.Bootstrap, position *float64) (string, error) {
				callbacks++
				now := time.Now().UTC()
				data.Projects = []domain.Project{{ID: created, Name: created, TeamIDs: []string{item.team}, Position: *position, CreatedAt: now, UpdatedAt: now}}
				return created, nil
			})
			after := documentPointStoredProject(t, f, projects[item.team])
			where, args := recordFencePredicate(workspace, []RecordKey{{"projects", created}}, f.dialect == "sqlite")
			stored := count(t, "SELECT COUNT(*) FROM workspace_metadata_records WHERE "+where, args...)
			recorded = count(t, eventCount, projects[item.team], created) - recorded
			if item.allowed {
				if addErr != nil || createErr != nil || stored != 1 || len(after.Resources) != len(before.Resources)+1 || events == 0 || recorded != 2 {
					t.Fatalf("add=%v create=%v stored=%d links=%d events=%d recorded=%d", addErr, createErr, stored, len(after.Resources), events, recorded)
				}
				return
			}
			if !errors.Is(addErr, ErrAuthForbidden) || !errors.Is(createErr, ErrAuthForbidden) {
				t.Errorf("add=%v create=%v", addErr, createErr)
			}
			if callbacks != 0 || stored != 0 || len(after.Resources) != len(before.Resources) || events != 0 || recorded != 0 {
				t.Errorf("a refused run wrote: callbacks=%d stored=%d links=%d events=%d recorded=%d", callbacks, stored, len(after.Resources), events, recorded)
			}
		})
	}
}

func TestPointProjectResourceSessionRevoked(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithProjectResourceSession(ContextWithActor(t.Context(), f.data.Viewer), token, allowProjectFixtureMethod)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err = pointProjectAdd(ctx, view, workspace, id, "revoked", func() error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("replayed callback after logout")
		}
		return f.Logout(t.Context(), token)
	})
	if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, id))
}

// A grant may be installed in one workspace while the registration lives
// elsewhere. Only the registration's workspace advances its policy epoch.
func pointProjectApplicationFixture(t *testing.T) (context.Context, scaleFixture, *SQLiteStore, string, func() error) {
	t.Helper()
	ctx, f, view, workspace, revoke, _, _ := pointProjectApplicationHomeFixture(t)
	return ctx, f, view, workspace, revoke
}

func pointProjectApplicationHomeFixture(t *testing.T) (context.Context, scaleFixture, *SQLiteStore, string, func() error, string, func() error) {
	t.Helper()
	f, _, workspace := coldIncrementalFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	other, err := f.CreateWorkspace(ctx, "Resource policy fixture", idgen.New("resource-policy-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	home := other.Workspace.URLKey
	var deleted bool
	purge := func() error {
		if err := f.DeleteWorkspace(context.Background(), home); err != nil {
			return err
		}
		deleted = true
		return nil
	}
	t.Cleanup(func() {
		if deleted {
			return
		}
		if err := purge(); err != nil {
			t.Error(err)
		}
	})
	app := domain.OAuthApplication{ID: idgen.New("app-"), ClientID: idgen.New("flow_client_"), Name: "Project fixture", Scopes: []string{"read", "write"}}
	key := domain.APIKey{ID: "resource-home", CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: "fixture", Scopes: []string{"write"}, OAuthClientID: app.ClientID, AuthorizationID: "resource-grant"}
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, home, "oauthApplications", app.ID, app)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = beginFenceTx(t, f.SQLiteStore)
	grant := domain.OAuthAuthorization{ID: key.AuthorizationID, ClientID: app.ClientID, UserID: key.CreatorID, Scopes: key.Scopes}
	journalScalePut(t, tx, workspace, "oauthAuthorizations", grant.ID, grant)
	journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	view.metadataResidency.requireCoverage = true
	for _, w := range []string{workspace, home} {
		if err := view.ReloadWorkspace(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	ctx = WithProjectResourceCredential(ctx, key, func(*domain.Bootstrap, string, []string) bool { return true })
	return ctx, f, view, workspace, func() error {
		app.Scopes = []string{"read"}
		tx := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, home, "oauthApplications", app.ID, app)
		return tx.Commit()
	}, other.Workspace.ID, purge
}

func TestPointProjectResourceApplicationHome(t *testing.T) {
	ctx, f, view, workspace, revoke := pointProjectApplicationFixture(t)
	const project = "ci-project-05"
	if err := pointProjectAdd(ctx, view, workspace, project, "first", nil); err != nil {
		t.Fatal(err)
	}
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := pointProjectAdd(ctx, view, workspace, project, "second", func() error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("unexpected second callback")
		}
		return revoke()
	})
	if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, project), "first")
}

func TestPointProjectRegistrationEpoch(t *testing.T) {
	const project = "ci-project-05"
	for _, action := range []string{"add", "create", "purge"} {
		t.Run(action, func(t *testing.T) {
			ctx, f, view, workspace, _, homeID, purge := pointProjectApplicationHomeFixture(t)
			if action == "purge" {
				err := pointProjectAdd(ctx, view, workspace, project, "denied", purge)
				if !errors.Is(err, ErrAuthForbidden) {
					t.Fatalf("deleted home: %v", err)
				}
				requirePointResources(t, documentPointStoredProject(t, f, project))
				return
			}
			if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", homeID); err != nil {
				t.Fatal(err)
			}
			if action == "create" {
				if err := pointProjectCreate(ctx, view, workspace, "registered-project", nil); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := pointProjectAdd(ctx, view, workspace, project, "allowed", nil); err != nil {
					t.Fatal(err)
				}
				requirePointResources(t, documentPointStoredProject(t, f, project), "allowed")
			}
			var epoch int64
			if err := f.db.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", homeID).Scan(&epoch); err != nil || epoch != 0 {
				t.Fatalf("initial home epoch=%d err=%v", epoch, err)
			}
		})
	}
}

func TestPointProjectRunRequesterTeam(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	requester, _ := rotationMember(t, f, true)
	const team = "run-public"
	if err := f.UpdateMemberRole(t.Context(), f.data.Workspace.ID, requester.ID, "guest"); err != nil {
		t.Fatal(err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	journalScalePut(t, tx, ws, "teams", team, domain.Team{ID: team, Name: "Public", Key: "PUB"})
	journalScalePut(t, tx, ws, "teamSettings", team, domain.TeamSettings{TeamID: team, Access: "public"})
	journalScalePut(t, tx, ws, "projects", summaryProjectID, domain.Project{ID: summaryProjectID, TeamIDs: []string{team}})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	run := WithProjectResourceRunScope(ctx, domain.APIKey{Scopes: []string{"write"}}, requester.ID)
	err := pointProjectAdd(run, view, ws, summaryProjectID, "guest", func() error {
		t.Fatal("callback ran outside the requester's teams")
		return nil
	})
	if !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("guest requester", err)
	}
	if err := pointProjectAdd(ctx, view, ws, summaryProjectID, "actor", nil); err != nil {
		t.Fatal(err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, summaryProjectID), "actor")
}

func TestPointProjectRegistrationLocks(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires row locks")
	}
	ctx, f, view, ws, _, home, _ := pointProjectApplicationHomeFixture(t)
	local := f.data.Workspace.ID
	client := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential).key.OAuthClientID
	homeKey, found, err := view.LookupOAuthApplicationHome(ctx, client)
	if err != nil || !found || homeKey == ws {
		t.Fatalf("application home found=%t key=%q err=%v", found, homeKey, err)
	}
	// Exercise both directions with the same pair of real epoch rows.
	for _, id := range []string{local, home} {
		if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO NOTHING", id); err != nil {
			t.Fatal(err)
		}
	}
	type location struct{ id, key string }
	check := func(project, registration location, client string, want error, wantOrder []string) {
		t.Helper()
		tx := beginFenceTx(t, view)
		a := newSmallRecordAttempt(view, tx, nil, project.key, copyStamp{workspaceID: project.id}, nil)
		foreign := smallRecordAttempt{tx: tx, base: copyStamp{workspaceID: registration.id}}
		epoch, err := a.authorizationEpoch(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		foreignEpoch, err := foreign.authorizationEpoch(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		fence := projectResourceFence{epoch: epoch, registration: &projectRegistrationFence{
			workspaceID: registration.id, home: registration.key, client: client, epoch: foreignEpoch,
		}}
		var order []string
		trace := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR SHARE") {
				order = append(order, args[0].(string))
			}
		})
		if err := fence.lockProjectEpochs(trace, a, false); err != want || !slices.Equal(order, wantOrder) {
			t.Fatalf("epoch order=%v want=%v err=%v want=%v", order, wantOrder, err, want)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	here, other := location{local, ws}, location{home, homeKey}
	both := []string{min(local, home), max(local, home)}
	check(here, other, client, nil, both)
	// The cold fixture registers client-0 locally. Check both locks in
	// reverse too, before trying the original client with the wrong home.
	check(other, here, "client-0", nil, both)
	// A changed home ends the attempt as soon as its epoch is locked.
	untilLookup := both
	if local < home {
		untilLookup = []string{local}
	}
	check(other, here, client, ErrConcurrentWrite, untilLookup)

	peer := beginFenceTx(t, f.SQLiteStore)
	defer peer.Rollback()
	if err := peer.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE", home).Scan(new(int64)); err != nil {
		t.Fatal(err)
	}
	calls, probes := 0, 0
	trace := WithSQLStatementObserver(ctx, func(q string) {
		if q == "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR SHARE NOWAIT" {
			probes++
		}
	})
	err = pointProjectAdd(trace, view, ws, summaryProjectID, "registered", func() error {
		calls++
		if calls == 2 {
			return peer.Rollback()
		}
		return nil
	})
	if err != nil || calls != 2 || probes != 2 {
		t.Fatalf("callbacks=%d probes=%d err=%v", calls, probes, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, summaryProjectID), "registered")
}
