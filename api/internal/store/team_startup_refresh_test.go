package store

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The first replica installs the app. Its subscription may not finish
// ReloadAllWorkspaces before setup. Only the second replica starts from
// that SQL image. Never insert a preference row for the generated user.
func TestTeamStartupBuiltinRefresh(t *testing.T) {
	t.Run("local", func(t *testing.T) { teamStartupRefresh(t, false, 0, false) })
	t.Run("peer-health", func(t *testing.T) { teamStartupRefresh(t, true, 0, false) })
}

func TestTeamStartupArchiveBurst(t *testing.T) {
	teamStartupRefresh(t, true, 202, false)
}

func TestTeamSetupPeerBeforeCreate(t *testing.T) {
	t.Run("before", func(t *testing.T) { teamStartupRefresh(t, false, 202, true) })
	t.Run("both", func(t *testing.T) { teamStartupRefresh(t, true, 202, true) })
}

func TestArchiveCheckpointGap(t *testing.T) {
	t.Run("occupied", func(t *testing.T) { teamStartupSequence(t, true, 202, false, peerAfterArchive, true) })
	t.Run("early-peer", func(t *testing.T) { teamStartupSequence(t, true, 202, false, peerBeforeArchive, false) })
}

func teamStartupRefresh(t *testing.T, peerHealth bool, burst int, beforeCreate bool) {
	teamStartupSequence(t, peerHealth, burst, beforeCreate, peerAfterArchive, false)
}

// The other replica can receive the last archive event before any
// project or team write changes the metadata revision. In that case
// its own installed directory is still current, but its journal is not.
func TestArchivePeerBeforeMetadata(t *testing.T) {
	teamStartupSequence(t, true, 214, false, peerCatchesArchive, false)
}

func TestTeamStartupStaleArchiveCheckpoint(t *testing.T) {
	// Checkpoint one also publishes the new built-in application.
	// The next three certify 192 archive entries at the same revision.
	teamStartupSequence(t, false, 266, false, peerDelayedInstall, false)
}

type startupPeerOrder int

const (
	peerAfterArchive startupPeerOrder = iota
	peerBeforeArchive
	peerCatchesArchive
	peerDelayedInstall
)

func teamStartupSequence(t *testing.T, peerHealth bool, burst int, beforeCreate bool, order startupPeerOrder, missCheckpoint bool) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Millisecond)
	if err != nil || !pass.exhausted {
		t.Fatalf("compact remaining parents: %+v %v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	hooks := []string{"webhook_startup_one", "webhook_startup_two"}
	if peerHealth || beforeCreate {
		tx := projectSplitTx(t, f)
		for _, id := range hooks {
			journalScalePut(t, tx, ws, "webhooks", id, domain.Webhook{
				ID: id, Enabled: true, URL: "https://example.test/event", TeamRestriction: "all",
			})
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	team := f.data.Teams[0]
	now := time.Now().UTC()
	at := now.AddDate(-1, 0, 0)
	issues := make([]domain.Issue, burst)
	if burst > 0 {
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		journalScalePut(t, tx, ws, "teamSettings", team.ID, domain.TeamSettings{TeamID: team.ID, AutoArchiveMonths: 6})
		for i := range issues {
			id := strconv.Itoa(90000 + i)
			issues[i] = domain.Issue{
				ID: idgen.New("issue"), Identifier: team.Key + "-" + id, Number: 90000 + i, Version: 1, Title: "Completed",
				Team: team, State: domain.WorkflowState{ID: "archive-completed", TeamID: team.ID, Name: "Completed", Type: "completed"},
				Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at, CompletedAt: &at,
			}
			if err := f.writeIssueRecord(ctx, tx, ws, issues[i]); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	start := func(first bool) *SQLiteStore {
		t.Helper()
		view := coldIncrementalReloadedView(t, f, ws)
		view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
		work := WithColdWork(ctx, "startup")
		if changed, err := view.EnsureBuiltinApplication(work, ws, true); err != nil || changed != first {
			t.Fatalf("startup first=%t: changed=%t err=%v", first, changed, err)
		}
		if err := view.SyncAllApplicationIdentities(work); err != nil {
			t.Fatal(err)
		}
		return view
	}
	view := start(true)
	var displaced *metadataLogicalSource
	if order == peerDelayedInstall {
		displaced, err = view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer displaced.Release()
	}
	var peer *SQLiteStore
	if order != peerAfterArchive && order != peerDelayedInstall {
		peer = start(false)
	}
	var trace WorkspaceReloadTrace
	verify := func(stage string) {
		t.Helper()
		sql, err := readMetadataStampWithCoverage(ctx, view.db, ws)
		if err != nil {
			t.Fatal(stage, err)
		}
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(stage, err)
		}
		defer source.Release()
		policy, head, ok := view.residentStamp(ws)
		known, found := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
		if !found {
			t.Fatal(stage, "lost known publication")
		}
		defer known.source.Release()
		t.Logf("%s: SQL=%+v logical=%+v behind=%t resident=%+v head=%d known=%+v trace=%+v",
			stage, sql, source.Stamp(), source.behind.Load(), policy, head, known.state.stamp, trace)
		// A point project insert need not publish a new policy. The
		// following team creation must publish both policy and source.
		if !ok || (policy != sql && (stage != "project" || !metadataStampPrecedes(policy, sql))) || source.Stamp() != sql || source.behind.Load() {
			t.Errorf("%s: local publication stale", stage)
		}
	}
	// A server that is behind serves its new team at once. The next write
	// that takes the workspace lock makes its copy current again.
	created := func(stage, teamID string) {
		t.Helper()
		if !beforeCreate && order != peerDelayedInstall {
			verify(stage)
			return
		}
		data, ok, err := view.WorkspaceMetadataScoped(ContextWithActor(ctx, f.data.Viewer), ws, MetadataRecordScope{Read: []RecordKey{{Kind: "teams", ID: teamID}}})
		if err != nil || !ok || !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID && team.Private }) {
			t.Fatalf("%s: this server does not serve the team: found=%t %v", stage, ok, err)
		}
		if err := view.checkResidentMutationCopy(ctx, ws); err != errMutationCopyStale {
			t.Fatalf("%s: expected a stale copy, got %v", stage, err)
		}
	}
	verify("first startup")
	var user string
	if err := f.db.QueryRowContext(ctx, "SELECT user_id FROM application_installations WHERE workspace_key=? AND client_id=?", ws, BuiltinApplicationClientID).Scan(&user); err != nil {
		t.Fatal(err)
	}
	var defaults int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('userSettings','notificationPreferences') AND record_key=?", ws, user).Scan(&defaults); err != nil || defaults != 0 {
		t.Fatalf("unexpected application defaults=%d err=%v", defaults, err)
	}
	if burst > 0 {
		before, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		read, found, err := view.BeginTeamMaintenanceRead(ctx, ws)
		if err != nil || !found {
			t.Fatal("maintenance read", found, err)
		}
		defer read.Close()
		for i, issue := range issues {
			scope := ScheduledIssueArchiveScope(team.ID, now)
			if _, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
				target.ArchivedAt = &now
				target.UpdatedAt = now
				RecordIssueActivity(data, target.ID, domain.ActivityEvent{ID: idgen.New("activity"), Type: "issue.archived", Actor: data.Viewer, CreatedAt: now, Metadata: domain.ActivityMetadata{"automation": "autoArchive"}})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if missCheckpoint && i+1 == 128 {
				release, ok := view.metadataResidency.reloadBuilds.tryLock(ws)
				if !ok {
					t.Fatal("cannot occupy build slot")
				}
				accepted := view.TryArchiveCheckpoint(ctx, ws, i+1)
				release()
				if accepted {
					t.Fatal("queued behind another rebuild")
				}
				continue
			}
			if got := view.TryArchiveCheckpoint(ctx, ws, i+1); got != ((i+1)%64 == 0) {
				t.Fatalf("checkpoint at %d = %t", i+1, got)
			}
		}
		read.Close()
		after, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
		if err != nil || after-before != int64(burst) {
			t.Fatalf("before=%d after=%d burst=%d err=%v", before, after, burst, err)
		}
		verify("archive")
		if order == peerCatchesArchive {
			prior, head, ok := peer.residentStamp(ws)
			if !ok || head != before {
				t.Fatalf("unexpected initial peer head %d, want %d", head, before)
			}
			var catchUp WorkspaceReloadTrace
			if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &catchUp), ws); err != nil {
				t.Fatal(err)
			}
			post, got, ok := peer.residentStamp(ws)
			if !ok || prior != post || got != after || catchUp.FullAttempts != 0 || catchUp.DeltaAttempts != 1 {
				t.Fatalf("peer before metadata: same=%t got=%d want=%d trace=%+v", prior == post, got, after, catchUp)
			}
		}
		rows, err := view.db.QueryContext(ctx, "SELECT payload FROM record_journal WHERE workspace_id=? AND seq>? ORDER BY seq", f.data.Workspace.ID, before)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		b := newMetadataHydrationBudget()
		n := 0
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if !consumeSearchJournalChange(&b, raw) {
				break
			}
			n++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if n == burst || n < 64 {
			t.Fatalf("fixture must exceed one allowance but fit a checkpoint: %d of %d", n, burst)
		}
		t.Logf("archive entries fit=%d/%d work left=%d", n, burst, b.work)
	}
	if peer == nil {
		peer = start(false)
	}
	verify("second startup")
	if order == peerDelayedInstall {
		known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
		if !ok {
			t.Fatal("missing archive directory")
		}
		defer known.source.Release()
		boundary := known.source.projectBoundary.Load()
		if boundary == nil || boundary.journal.head-known.state.journal.head != 192 {
			t.Fatalf("missing archive checkpoint from %d", known.state.journal.head)
		}
		// A peer write has committed, but the install target changed.
		if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), peer, ws, "ci-project-05", "link-ci-project-05", nil); err != nil {
			t.Fatal(err)
		}
		delayed, err := peer.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		view.installLogicalCandidate(ws, delayed, displaced, nil)
		if !known.source.behind.Load() {
			t.Fatal("stale directory expected")
		}
	}
	const teamID, projectID = "startup-team", "startup-project"
	creator := f.data.Viewer
	write := WithWorkspaceReloadTrace(ContextWithActor(ctx, creator), &trace)
	name := "Progress"
	input := domain.ProjectMutationInput{Name: &name, TeamIDs: []string{f.data.Teams[0].ID}}
	err = view.CreateProjectRecord(write, ws, input, func(data *domain.Bootstrap, position *float64) (string, error) {
		now := time.Now().UTC()
		data.Projects = []domain.Project{{
			ID: projectID, Name: name, TeamIDs: input.TeamIDs, Position: *position,
			Status: data.ProjectStatuses[0], CreatedAt: now, UpdatedAt: now,
		}}
		return projectID, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if order != peerDelayedInstall {
		verify("project")
	} else if err := view.checkResidentMutationCopy(ctx, ws); err != errMutationCopyStale {
		t.Fatalf("expected stale project patch, got %v", err)
	}
	if beforeCreate {
		// A peer can publish webhook health after the project but before
		// createTeam runs its preflight. Leave the two baselines intact.
		worker := coldIncrementalReloadedView(t, f, ws)
		now := time.Now().UTC()
		if handled, err := worker.TryWebhookHealth(ctx, ws, hooks[0], &now); !handled || err != nil {
			t.Fatalf("before create: handled=%t err=%v", handled, err)
		}
		hooks = hooks[1:]
	}
	write, cold := WithColdScope(write, "POST /api/workspaces/{workspaceKey}/teams")
	defer cold.Close()
	write = WithAuditRequest(write, AuditRequest{UserID: creator.ID, ActorID: creator.ID, ActorType: AuditActorUser})
	err = view.CreateTeamRecords(write, ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: teamID}, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: teamID, Key: "START", Name: "Private", Private: true})
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[teamID] = domain.TeamSettings{TeamID: teamID, Access: "private", Timezone: "Etc/UTC"}
		if data.CycleSettings == nil {
			data.CycleSettings = map[string]domain.CycleSettings{}
		}
		data.CycleSettings[teamID] = domain.CurrentCreationDefaults().Team.NewTeamCycleSettings()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	created("team", teamID)
	added, err := view.ChangeTeamMembership(write, TeamMembershipChangeRequest{
		WorkspaceID: f.data.Workspace.ID, TeamID: teamID, UserID: creator.ID,
		Member: true, Role: "owner", Origin: domain.TeamMemberOriginManual, RetryConcurrentWrites: true,
	})
	if err != nil || len(added.Changes) != 1 {
		t.Fatalf("owner membership: changes=%+v err=%v", added.Changes, err)
	}
	created("membership", teamID)
	names, found, err := view.BeginMemberDirectoryRead(write, ws, true)
	if err != nil || !found {
		t.Fatalf("member names: found=%t err=%v", found, err)
	}
	defer names.Close()
	change := added.Changes[0]
	auditID := idgen.New("audit_")
	audit := WithMetadataFields(context.WithoutCancel(write), "auditLog")
	err = view.MutateWorkspaceScoped(audit, ws, "team_member.updated", teamID, map[string]any{"auditEntries": len(added.Changes)}, MetadataRecordScope{}, func(data *domain.Bootstrap) error {
		member, team := names.Users[change.UserID], names.Teams[teamID]
		entry := domain.AuditLogEntry{
			ID: auditID, Actor: creator, Action: change.Action, ResourceType: "team_member", ResourceID: change.UserID, CreatedAt: time.Now().UTC(),
			Metadata: map[string]any{
				"teamId": teamID, "teamKey": team.Key, "teamName": team.Name, "roleAfter": change.RoleAfter,
				"userId": change.UserID, "userName": member.Name, "userEmail": member.Email, "selfService": true,
				"source": "manual", "reason": "team_created", "origin": domain.TeamMemberOriginOrDefault(change.Origin),
			},
		}
		data.AuditLog = append([]domain.AuditLogEntry{entry}, data.AuditLog...)
		return nil
	})
	if err != nil {
		t.Fatal("audit", err)
	}
	verify("audit")
	wantDelta := 0
	if beforeCreate || order == peerDelayedInstall {
		wantDelta++
	}
	if peerHealth {
		// The remaining health transitions commit between the audit and
		// application preflight. Keep both startup baselines untouched.
		before, _, _ := view.residentStamp(ws)
		worker := coldIncrementalReloadedView(t, f, ws)
		now := time.Now().UTC()
		for _, id := range hooks {
			if handled, err := worker.TryWebhookHealth(ctx, ws, id, &now); !handled || err != nil {
				t.Fatalf("health %s: handled=%t err=%v", id, handled, err)
			}
		}
		sql, err := readMetadataStampWithCoverage(ctx, view.db, ws)
		if err != nil || sql.revision != before.revision+int64(len(hooks)) {
			t.Fatalf("unexpected health revisions: before=%+v SQL=%+v err=%v", before, sql, err)
		}
		for _, replica := range []*SQLiteStore{peer, view} {
			known, found := knownColdPublication(coldLabelCacheKey{replica.metadataResidency, ws})
			if !found {
				t.Fatal("lost startup directory")
			}
			resident, _, _ := replica.residentStamp(ws)
			base := &coldPublishBase{workspace: ws, source: known.source, state: known.state, boundedCatchUp: true}
			candidate, err := replica.prepareColdPublication(ctx, base)
			t.Logf("first=%t known=%+v resident=%+v SQL=%+v candidate=%t err=%v", replica == view, known.state.stamp, resident, sql, candidate != nil, err)
			if err != nil || candidate == nil || candidate.state.stamp != sql {
				t.Errorf("first=%t cannot prove interval: %v", replica == view, err)
			}
			if candidate != nil {
				candidate.close()
			}
			base.release()
		}
		if err := peer.tryReloadKnownPublication(ctx, ws, true); err != nil {
			t.Error("peer before extension", err)
		}
		// The writer must still perform its own preflight.
		wantDelta++
	}
	if changed, err := view.EnsureBuiltinApplication(write, ws, true); err != nil || !changed {
		t.Fatalf("extend: changed=%t err=%v", changed, err)
	}
	verify("extension")
	if trace.FullAttempts != 0 || trace.DeltaAttempts != wantDelta {
		t.Errorf("unexpected writer refresh: %+v", trace)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='team_member.updated'", f.data.Workspace.ID, teamID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("membership events=%d err=%v", count, err)
	}
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events WHERE workspace_id=? AND id=?", f.data.Workspace.ID, auditID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("membership audits=%d err=%v", count, err)
	}
	if err := peer.tryReloadKnownPublication(ctx, ws, true); err != nil {
		t.Fatal("peer", err)
	}
	source, err := peer.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"users", "projects"}}, 2<<20)
	if err != nil || !slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == user && u.CanDelegateTo(teamID) }) ||
		!slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == projectID }) {
		t.Fatalf("peer lost team grant or project: %v", err)
	}
}

func TestArchiveCheckpointRefusals(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	view := coldIncrementalReloadedView(t, f, ws)
	r := view.metadataResidency
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	start := base.source.projectBoundary.Load()
	before, applied, _ := view.residentStamp(ws)
	tx := projectSplitTx(t, f)
	if err := writeContentRecord(ctx, tx, ws, "comment", "issue", domain.Comment{ID: "external", Body: "comment"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	decline := func(ctx context.Context, reason string) {
		t.Helper()
		if view.TryArchiveCheckpoint(ctx, ws, 64) {
			t.Fatalf("%s accepted", reason)
		}
		stamp, head, _ := view.residentStamp(ws)
		if stamp != before || head != applied || base.source.projectBoundary.Load() != start {
			t.Fatal(reason, "advanced")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	decline(canceled, "canceled")
	func() {
		release, ok := r.reloadBuilds.tryLock(ws)
		if !ok {
			t.Fatal("busy build")
		}
		defer release()
		decline(ctx, "builder busy")
	}()
	func() {
		view.writeMu.Lock()
		defer view.writeMu.Unlock()
		decline(ctx, "writer busy")
	}()
	func() {
		work := r.work
		old := work.limit
		work.limit = 1
		defer func() { work.limit = old }()
		decline(ctx, "no work allowance")
	}()
	func() {
		atInstall, cancel := context.WithCancel(ctx)
		defer cancel()
		hook := func() { cancel() }
		old := residentReloadBeforeInstall.Swap(&hook)
		defer residentReloadBeforeInstall.Store(old)
		decline(atInstall, "canceled before install")
		if atInstall.Err() == nil {
			t.Fatal("install hook was not reached")
		}
	}()
	if !view.TryArchiveCheckpoint(ctx, ws, 64) || base.source.projectBoundary.Load() == start {
		t.Fatal("did not recover")
	}
	start = base.source.projectBoundary.Load()
	before, applied, _ = view.residentStamp(ws)
	p := incrementalSplitProject(t, f, projectSplitCompact)
	q := p
	q.Comments = []domain.Comment{{ID: p.Comments[0].ID, Body: "unreported edit"}}
	tx = projectSplitTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, ws, &p, &q); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	decline(ctx, "child without a matching parent")
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("checkpoint retained %d bytes", used)
	}
}
