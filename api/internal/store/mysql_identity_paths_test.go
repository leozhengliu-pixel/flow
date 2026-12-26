package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Keep the controls independent of the builders under test. SQL fragments
// and positional bindings below are from b92134246, expanded for MySQL.
const (
	mainPlanStamp    = `workspace_id,(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?)`
	mainPlanRoot     = "SELECT " + mainPlanStamp + " FROM workspace_states WHERE workspace_key=?"
	mainPlanCoverage = `CASE WHEN EXISTS(SELECT 1 FROM record_journal_coverage WHERE workspace_key=?)
		OR EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=? AND (?='' OR tx_id<>?))
		OR NOT EXISTS(SELECT 1 FROM record_journal_mode WHERE id=1 AND enabled=1) THEN 1 ELSE 0 END`
	mainPlanAccess = "SELECT " + mainPlanStamp + `,COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=CAST(workspace_states.workspace_id AS BINARY)),0),m.generation,m.enabled FROM workspace_states CROSS JOIN record_journal_mode m WHERE workspace_key=? AND m.id=1`
	mainPlanMember = `SELECT w.workspace_id,j.generation,COALESCE(a.epoch,0),COALESCE(h.head,0)
		FROM workspace_states w
		JOIN workspace_memberships m ON m.workspace_id=w.workspace_id
		JOIN auth_users u ON u.id=m.user_id
		CROSS JOIN record_journal_mode j
		LEFT JOIN workspace_authz_epochs a ON a.workspace_id=CAST(w.workspace_id AS BINARY)
		LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=CAST(w.workspace_id AS BINARY)
		WHERE w.workspace_key=? AND m.user_id=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL AND j.id=1 AND j.enabled=1`
	mainPlanPeer    = `SELECT w.workspace_id,(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r WHERE r.workspace_key=w.workspace_key AND r.kind=?),COALESCE(j.head,0),COALESCE(e.head,0),COALESCE(a.epoch,0),EXISTS(SELECT 1 FROM domain_event_sequencing q WHERE q.workspace_id=w.workspace_id) FROM workspace_states w LEFT JOIN workspace_record_journal_heads j ON j.workspace_id=w.workspace_id LEFT JOIN workspace_event_seq e ON e.workspace_id=w.workspace_id LEFT JOIN workspace_authz_epochs a ON a.workspace_id=w.workspace_id WHERE w.workspace_key=?`
	mainPlanMarkers = `EXISTS(SELECT 1 FROM record_journal_event_pending p WHERE p.workspace_id=CAST(w.workspace_id AS BINARY))
		OR EXISTS(SELECT 1 FROM record_journal j WHERE j.workspace_id=w.workspace_id AND j.seq IS NULL AND NOT EXISTS (SELECT 1 FROM domain_event_sequencing q WHERE q.event_id=CAST(j.id AS BINARY) AND q.workspace_id=CAST(j.workspace_id AS BINARY)))`
	mainPlanCount = `SELECT COUNT(*) FROM (SELECT workspace_key FROM record_journal_coverage
		UNION SELECT workspace_key FROM record_journal_dirty
		UNION SELECT w.workspace_key FROM workspace_states w WHERE (` + mainPlanMarkers + `)) uncovered`
	mainPlanPage = `SELECT workspace_key FROM (SELECT workspace_key FROM record_journal_coverage WHERE workspace_key>=?
		UNION SELECT workspace_key FROM record_journal_dirty WHERE workspace_key>=?
		UNION SELECT w.workspace_key FROM workspace_states w WHERE w.workspace_key>=? AND (` + mainPlanMarkers + `)) uncovered ORDER BY workspace_key LIMIT 128`
)

func planControl(q string, positions ...int) func([]any) identitySQL {
	return func(args []any) identitySQL {
		if len(positions) == 0 {
			return identitySQL{q, args}
		}
		var selected []any
		for _, i := range positions {
			selected = append(selected, args[i])
		}
		return identitySQL{q, selected}
	}
}

func (f identityPlanFixture) identityProbes(t *testing.T, ctx context.Context) []identityProbe {
	t.Helper()
	s, w := f.SQLiteStore, f.key
	projectSource := func(w string) (domain.Bootstrap, copyStamp, *metadataLogicalSource) {
		t.Helper()
		stamp, err := readMetadataStamp(ctx, s.db, w)
		if err != nil {
			t.Fatal(err)
		}
		data := domain.Bootstrap{Workspace: domain.Workspace{ID: stamp.workspaceID, URLKey: w}, Projects: []domain.Project{{ID: "project_one"}, {ID: "project_two"}, {ID: "project_three"}}}
		source, err := captureMetadataLogicalSource(ctx, data, stamp)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(source.Release)
		if index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false); err != nil || index == nil {
			t.Fatalf("project index: %v", err)
		}
		return data, stamp, source
	}
	data, stamp, source := projectSource(w)
	// Keep the two views on the same database. Only the bounded view takes
	// the short document-session and directory recovery paths.
	installed := map[string]domain.Bootstrap{w: data}
	bounded := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency(), startupLock: s.startupLock, workspaces: installed, maxStateBytes: s.maxStateBytes}
	bounded.metadataResidency.stamps[w] = stamp
	full := &SQLiteStore{db: s.db, dialect: s.dialect, workspaces: installed}
	session := func(ctx context.Context) *IssueReadSnapshot {
		return &IssueReadSnapshot{store: s, live: ctx, ctx: ctx, workspaceID: f.id, epoch: f.epoch}
	}
	attempt := func(run func(context.Context, *smallRecordAttempt) error) func(context.Context) error {
		return func(ctx context.Context) error {
			tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				return err
			}
			defer tx.Rollback()
			owner := &ResourceRead{store: s}
			defer owner.Close()
			return run(ctx, newSmallRecordAttempt(s, tx, owner, w, stamp, source))
		}
	}
	progress := func(ctx context.Context) error {
		tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
		prefix := "pg" + progressJobKey(f.id, "project_one") + ":"
		job := PostCommitJob{ID: prefix + f.event, Workspace: w, Subject: f.event, Token: "held", Kind: PostCommitProjectProgress, IDs: []string{"project_one"}}
		page := progressPage{workspaceID: f.id}
		if err := page.collect(ctx, tx, job, prefix); err != nil {
			return err
		}
		if page.seq != 10 || len(page.jobs) != 3 {
			return fmt.Errorf("progress cursor %d peers %d", page.seq, len(page.jobs))
		}
		return nil
	}
	probes := []identityProbe{
		{name: "search-stamp", match: "search-index", main: planControl(`SELECT m.generation,COALESCE((SELECT a.epoch FROM workspace_authz_epochs a WHERE a.workspace_id=CAST(w.workspace_id AS BINARY)),0),(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r WHERE r.workspace_key=? AND r.kind='search-index'),(SELECT COALESCE(SUM(v.version),0) FROM record_versions v WHERE v.workspace_key=? AND v.field=?) FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=? AND m.id=1 AND m.enabled=1`, 0, 1, 2, 3, 4), run: func(ctx context.Context) error {
			if s.readSearchMetadataStamp(ctx, w, f.id, []string{"projects"}).generation == "" {
				return fmt.Errorf("missing search stamp")
			}
			return nil
		}},
		{name: "attachment-permissions", match: "field='documents'", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			_, err := a.lockAttachmentRecord(ctx, "doc", []domain.DocumentPermission{{ID: "perm", DocumentID: "doc"}})
			return err
		})},
		{name: "member", match: "COALESCE(h.head,0)", main: func([]any) identitySQL { return identitySQL{mainPlanMember, []any{w, f.user}} }, run: func(ctx context.Context) error {
			_, _, _, err := s.ReadMemberJournalStamp(ctx, w, f.user)
			return err
		}},
		{name: "access-before-journal", match: "FROM workspace_states WHERE", main: planControl(mainPlanRoot), run: func(ctx context.Context) error {
			startup := &SQLiteStore{db: &sqlDatabase{DB: s.db.DB, dialect: s.dialect}, dialect: s.dialect}
			_, _, err := startup.accessStampAndEpoch(ctx, w)
			return err
		}},
		{name: "access-coverage", match: "workspace_authz_epochs", main: planControl(mainPlanAccess, 0, 1, 6), run: func(ctx context.Context) error {
			var gaps int
			_, _, err := s.readAccessStamp(ctx, s.db, w, &gaps)
			return err
		}},
		{name: "access", match: "workspace_authz_epochs", main: planControl(mainPlanAccess, 0, 1, 2), run: func(ctx context.Context) error {
			_, _, err := s.accessStampAndEpoch(ctx, w)
			return err
		}},
		{name: "write-access", match: "workspace_authz_epochs", main: planControl(mainPlanAccess, 0, 1, 2), run: func(ctx context.Context) error {
			_, _, err := s.readAccessStampForWrite(ctx, s.db, w, nil, &WriteCollections{Projects: true, Documents: true, Cycles: true}, nil)
			return err
		}},
		{name: "save-split", match: "projects.live", main: planControl(mainPlanAccess, 0, 1, 10), run: func(ctx context.Context) error {
			save := documentSaveStamp{id: "doc"}
			_, _, err := s.readAccessStampForWrite(ctx, s.db, w, &save.gaps, nil, &save)
			return err
		}},
		{name: "save-session", main: func([]any) identitySQL {
			return identitySQL{"SELECT created_at FROM auth_sessions WHERE token_hash=?", []any{tokenHash(f.token)}}
		}, match: "FROM auth_sessions CROSS JOIN workspace_states", run: func(ctx context.Context) error {
			bounded.DocumentSaveSession(ctx, w, "doc", f.user, f.token)
			return ctx.Err()
		}},
		{name: "summary-session", main: planControl("SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=CAST(w.workspace_id AS BINARY)),0),m.generation,m.enabled FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_id=? AND m.id=1", 1), match: "LEFT JOIN auth_sessions", run: func(ctx context.Context) error { return session(ctx).ValidateSummarySession(f.token, f.user) }},
		{name: "realtime-session", main: func([]any) identitySQL { return identitySQL{mainPlanMember, []any{w, f.user}} }, match: "LEFT JOIN workspace_authz_epochs", run: func(ctx context.Context) error { return session(ctx).ValidateRealtimeSession(ctx, w, f.token, f.user) }},
		{name: "realtime-notification", match: "LEFT JOIN workspace_metadata_records p", run: func(ctx context.Context) error {
			_, release, err := s.RealtimeNotificationPayload(ctx, w, f.id, f.token, f.user, "notice")
			if release != nil {
				release()
			}
			return err
		}},
		{name: "barrier", match: "JOIN record_journal_events r", run: func(ctx context.Context) error {
			_, err := s.ReadJournalBarrier(ctx, w, f.id, f.user, f.event)
			return err
		}},
		{name: "peer", match: "workspace_event_seq e", main: planControl(mainPlanPeer), run: func(ctx context.Context) error {
			_, err := s.WorkspacePeerState(ctx, w)
			return err
		}},
		{name: "installed-peer", match: "workspace_event_seq e", main: planControl(mainPlanPeer, 0, 5), run: func(ctx context.Context) error {
			_, err := bounded.workspacePeerState(ctx, w, true)
			return err
		}},
		{name: "workspace-id", match: "SELECT workspace_id", main: planControl("SELECT workspace_id FROM workspace_states WHERE workspace_key=?"), run: func(ctx context.Context) error {
			_, err := s.WorkspaceIDForKey(ctx, w)
			return err
		}},
		{name: "project-body", match: "JOIN record_versions v", run: func(ctx context.Context) error {
			item, _, _, _, err := s.ReadLiveProjectEvent(ctx, w, f.id, f.epoch, "project_one")
			if err == nil && item.ID != "project_one" {
				return fmt.Errorf("missing live project")
			}
			return err
		}},
		{name: "dependencies", match: "FROM record_versions v", run: func(ctx context.Context) error {
			_, _, ok, err := s.readProjectEventDependencies(ctx, w, "project_one", []string{"project_two", "project_three"})
			if err == nil && !ok {
				return fmt.Errorf("missing dependencies")
			}
			return err
		}},
		{name: "project-check", match: "JOIN record_versions v", run: func(ctx context.Context) error {
			ok, err := s.LinkedProjectEventCurrent(ctx, w, f.id, f.epoch, "project_one", "1", []ProjectEventDependency{{ID: "project_two", Version: 1}})
			if err == nil && !ok {
				return fmt.Errorf("project proof not current")
			}
			return err
		}},
		{name: "editor-members", match: "EXISTS(SELECT 1 FROM workspace_memberships", main: planControl("SELECT 1 FROM workspace_memberships WHERE workspace_id=? LIMIT 1", 2), run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			r := issueEditorLookups{store: s, ctx: ctx, tx: a.tx, workspace: w, workspaceID: f.id, localMembers: true, former: map[string]bool{}}
			defer r.close()
			return r.loadFormer()
		})},
		{name: "editor-lock", main: planControl("SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=? FOR SHARE", 0, 1), match: "SELECT expires_at FROM auth_sessions", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			return lockDocumentEditorSession(ctx, a.tx, f.token, f.user)
		})},
		{name: "delete-window", match: "SELECT h.head,h.pruned", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			fence := documentDeleteFence{stamp: copyStamp{workspaceID: f.queued + "-id"}, head: 9}
			return fence.checkJournal(ctx, a, f.queued+"-10", 0)
		})},
		{name: "receiver-root", match: "SUBSTR(data,", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			return a.readReceiverRoot(ctx, &MetadataCollectionRead{})
		})},
		{name: "receiver-check", match: "SELECT w.workspace_key,w.workspace_id,CASE", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			_, _, err := a.lightRecipientsCheck(ctx)
			return err
		})},
		{name: "issue-project", match: "FROM workspace_metadata_records", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			r := issueRowInputs{issueHotInputs: issueHotInputs{store: s}, workspace: w, tx: a.tx}
			defer r.close()
			_, err := r.completeProject(ctx, data.Projects[0])
			return err
		})},
		{name: "priority", match: "priority_inputs", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			var issue domain.Issue
			issue.Team.ID, issue.State.Type = "team", "started"
			inputs := domain.Bootstrap{CycleSettings: map[string]domain.CycleSettings{"team": {Enabled: true, AutoAddActive: true}}}
			read := IssueWriteAuthorizationRead{pointStamp: stamp}
			read.query.Workspace = w
			p := issuePriorityInputs{data: &inputs, target: &issue, source: &metadataLogicalSource{stamp: copyStamp{revision: -1}}}
			return s.checkPriorityInputs(ctx, a.tx, &read, &p, 2)
		})},
		{name: "project-fence", match: "p.blob_key", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			_, err := a.beginProjectResourceFence(ctx, "project_one")
			return err
		})},
		{name: "summary-fence", match: "SELECT b.version,p.version", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			fence, err := a.readProjectResourceFence(ctx, "project_one", true)
			if err != nil {
				return err
			}
			if fence == nil {
				return fmt.Errorf("missing project fence")
			}
			return fence.checkSummaryPreparation(ctx, a, data)
		})},
		{name: "workflow-runs", match: "h.field='workflowRuns'", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			_, err := readWorkflowHistoryRows(ctx, a.tx, a.owner, w)
			return err
		})},
		{name: "workflow-definitions", match: "d.field='workflowDefinitions'", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			return a.readNotifyDefinitions(ctx, "definition", &workflowNotifyInputs{})
		})},
		{name: "webhook-health", match: "h.field='webhooks'", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			_, err := a.webhookRows(ctx)
			return err
		})},
		{name: "progress-page", background: true, match: "SELECT id,source_seq,1 AS claimed,data FROM post_commit_jobs", run: progress},
		{name: "progress-mapping", background: true, match: "SELECT e.event_id,j.seq FROM record_journal_events e", run: progress},
		{name: "retain-progress", background: true, match: "SELECT q.id,j.seq FROM post_commit_jobs q", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			return retainProgressJobSequences(ctx, a.tx, f.id, []string{f.event, w + "-9"})
		})},
	}
	for _, suffix := range []string{"", "-queued"} {
		key, projectStamp, projectIndex := w, stamp, source
		if suffix != "" {
			if f.queued == "" {
				continue
			}
			key = f.queued
			_, projectStamp, projectIndex = projectSource(key)
		}
		probes = append(probes,
			identityProbe{name: "directory" + suffix, match: "THEN m.generation ELSE '' END", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
				owner := &ResourceRead{store: bounded}
				defer owner.Close()
				return owner.recoverDirectoryFields(ctx, a.tx, key, projectStamp, []string{"workspace", "projects"}, directoryProjects)
			})},
			identityProbe{name: "reverse-projects" + suffix, match: "SUM(version)", run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
				edit := residentDocumentEdit{store: s, workspace: key, base: &documentPointBase{selectedID: "doc"}, owner: a.owner, saveFence: &documentSaveFence{stamp: projectStamp}}
				_, indexed, err := edit.prepareReverseProjects(ctx, a.tx, projectIndex, nil)
				if err == nil && !indexed {
					return fmt.Errorf("expected indexed projects")
				}
				return err
			})},
		)
	}
	// An unnumbered journal entry also reaches the sequencing anti-join.
	for _, saveCase := range []struct{ name, workspace string }{{"save-access", w}, {"save-queued", f.queued}} {
		probes = append(probes, identityProbe{name: saveCase.name, match: "projects.live", main: planControl(mainPlanAccess, 0, 1, 10), run: func(ctx context.Context) error {
			save := documentSaveStamp{id: "doc"}
			_, _, err := s.readAccessStampForWrite(ctx, s.db, saveCase.workspace, &save.gaps, &WriteCollections{Documents: true, Projects: true}, &save)
			return err
		}})
	}
	for _, lock := range []string{"", " FOR SHARE"} {
		probes = append(probes, identityProbe{name: "stamp" + lock, match: "FROM workspace_states WHERE", main: planControl(mainPlanRoot + lock), run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			_, err := readMetadataStampLocked(ctx, a.tx, w, lock)
			return err
		})}, identityProbe{name: "coverage" + lock, match: "FROM workspace_states WHERE", main: planControl("SELECT " + mainPlanStamp + ", (" + mainPlanCoverage + ") FROM workspace_states WHERE workspace_key=?" + lock), run: attempt(func(ctx context.Context, a *smallRecordAttempt) error {
			_, err := readMetadataStampWithCoverageLocked(ctx, a.tx, w, lock)
			return err
		})})
	}
	probes = append(probes, f.identityDeliveryProbes(full, bounded)...)
	if identityBacklog != nil {
		probes = append(probes, identityBacklog(f))
	}
	return append(probes, f.identityOwnerProbes(full, bounded)...)
}

var identityBacklog func(identityPlanFixture) identityProbe

func identityDiscussion(base scaleFixture, view *SQLiteStore, issue domain.Issue) identityProbe {
	return identityProbe{name: "discussion", match: "COALESCE((SELECT generation FROM record_journal_mode", main: planControl(mainPlanRoot), run: func(ctx context.Context) error {
		ctx = ContextWithActor(withMutationAggregateID(ctx, issue.ID), base.data.Viewer)
		var releases []func()
		defer func() {
			for _, release := range releases {
				release()
			}
		}()
		ctx = WithMetadataOutputOwner(ctx, func(cleanup func()) bool { releases = append(releases, cleanup); return true })
		return view.mutateBoundedLegacyDiscussion(ctx, base.data.Workspace.URLKey, "comment.created", nil, func(data *domain.Bootstrap) (string, error) {
			if data.Comments == nil {
				data.Comments = map[string][]domain.Comment{}
			}
			if data.Activities == nil {
				data.Activities = map[string][]domain.ActivityEvent{}
			}
			data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: idgen.New("comment_"), Body: "plan", User: data.Viewer, Version: 1, CreatedAt: issue.CreatedAt})
			data.Activities[issue.ID] = append(data.Activities[issue.ID], domain.ActivityEvent{ID: idgen.New("activity_"), Type: "comment.created", Actor: data.Viewer, CreatedAt: issue.CreatedAt})
			return issue.ID, nil
		})
	}}
}

func (f identityPlanFixture) identityDeliveryProbes(full, bounded *SQLiteStore) []identityProbe {
	s, w := f.SQLiteStore, f.key
	owner := func(ctx context.Context) context.Context { return WithDeliveryWorkspace(ctx, f.id) }
	selection := NotificationDeliverySelection{Statuses: []string{"pending"}, Limit: 10}
	const mainPrune = `DELETE FROM metadata_search_documents WHERE workspace_key=? AND field=?
		AND NOT EXISTS (SELECT 1 FROM workspace_metadata_records m WHERE m.workspace_key=? AND m.field=? AND m.record_key=CAST(metadata_search_documents.record_key AS BINARY))`
	const due = ` FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND status IN (?) AND next_attempt_at<=? ORDER BY next_attempt_at,id LIMIT 10`
	return []identityProbe{
		{name: "document-search", match: "FROM metadata_search_documents d", main: planControl(`SELECT record_key FROM metadata_search_documents WHERE workspace_key=? AND field=? AND (LOWER(content) LIKE ? ESCAPE '!') LIMIT ?`), run: func(ctx context.Context) error {
			ids, err := s.SearchDocumentIDs(ctx, w, []string{"plan"}, true, 10)
			if err == nil && len(ids) != 1 {
				return fmt.Errorf("expected one search hit")
			}
			return err
		}},
		{name: "search-repair", background: true, match: "SELECT record_key FROM metadata_search_documents", main: planControl(mainPrune), run: func(ctx context.Context) error {
			return s.pruneMySQLMetadataSearchDocuments(ctx, w, "documents")
		}},
		{name: "search-recheck", background: true, match: "AND record_key IN (?)", main: planControl(mainPrune, 0, 1, 2, 3), run: func(ctx context.Context) error {
			orphan := func() error {
				_, err := s.db.DB.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content)
					VALUES(?,'documents','orphan','plan') ON DUPLICATE KEY UPDATE content='plan'`, w)
				return err
			}
			if err := orphan(); err != nil {
				return err
			}
			observe := ctx.Value(sqlStatementObserverKey{}).(func(string, []any))
			path := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.Contains(q, "NOT EXISTS") {
					observe(q, args)
				}
			})
			if err := s.pruneMySQLMetadataSearchDocuments(path, w, "documents"); err != nil {
				return err
			}
			// Restore the pre-delete row for both replays.
			return orphan()
		}},
		{name: "receiver-user", match: "field='users'", run: func(ctx context.Context) error {
			read := WebhookDeliveryRead{store: s, workspace: w, source: &metadataLogicalSource{stamp: copyStamp{workspaceID: f.id, revision: -1}}}
			defer read.Close()
			return read.readCurrentUsers(ctx, map[string]bool{f.user: true}, map[string]bool{})
		}},
		{name: "webhook", match: "field='webhooks'", main: planControl(`SELECT data,(SELECT MIN(i.user_id) FROM application_installations i
			WHERE i.workspace_key=workspace_metadata_records.workspace_key AND i.client_id=NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(workspace_metadata_records.data USING utf8mb4), '$.applicationClientId')), 'null')
			AND CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(i.data USING utf8mb4), '$.active')), 'null') AS CHAR) IN ('true','1'))
		FROM workspace_metadata_records WHERE workspace_key=? AND field='webhooks' AND record_key=CAST(? AS BINARY)`, 1, 2), run: func(ctx context.Context) error {
			_, err := full.WebhookForDelivery(owner(ctx), w, "hook")
			return err
		}},
		{name: "webhook-event", match: "SELECT e.event_type,e.aggregate_id", main: planControl(`SELECT e.event_type,e.aggregate_id FROM domain_events e
		JOIN workspace_states w ON w.workspace_id=e.workspace_id WHERE e.id=? AND w.workspace_key=?`, 0, 1), run: func(ctx context.Context) error {
			_, _, err := s.WebhookDeliveryEventReference(owner(ctx), w, f.event)
			return err
		}},
		{name: "webhook-insert", match: "INSERT INTO webhook_deliveries", main: func(args []any) identitySQL {
			return identitySQL{`INSERT INTO webhook_deliveries(id,workspace_key,webhook_id,secret_ref,kind,event_id,event_type,action,url,status,attempt,max_attempts,next_attempt_at,lease_until,response_status,response_body,error_text,duration_ms,attempts,redelivery_of,created_at,updated_at,completed_at,payload,public_team_ids) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, args[:25]}
		}, run: func(ctx context.Context) error {
			delivery := domain.WebhookDelivery{ID: w, WorkspaceKey: w, WebhookID: "hook", EventID: f.event, Payload: []byte(`{"organizationId":"` + f.id + `"}`)}
			_, err := s.EnqueueWebhookDelivery(owner(ctx), delivery)
			if err != nil {
				return err
			}
			_, err = s.db.DB.ExecContext(ctx, "DELETE FROM webhook_deliveries WHERE id=?", w)
			return err
		}},
		{name: "chat-by-id", match: "FROM chat_integrations", main: planControl("SELECT payload FROM chat_integrations WHERE provider=? AND connection_id=?", 0, 1), run: func(ctx context.Context) error {
			_, err := s.ChatIntegrationByID(owner(ctx), "plan", w)
			return err
		}},
		{name: "chat-by-workspace", match: "FROM chat_integrations", main: planControl("SELECT payload FROM chat_integrations WHERE workspace_key=? AND provider=?", 0, 1), run: func(ctx context.Context) error {
			_, err := s.ChatIntegration(owner(ctx), w, "plan")
			return err
		}},
		{name: "due", background: true, match: "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery'", main: planControl("SELECT data"+due, 0, 1, 2), run: func(ctx context.Context) error {
			_, err := full.NotificationDeliveries(owner(ctx), w, selection, time.Now())
			return err
		}},
		{name: "due-bounded", background: true, match: "SELECT OCTET_LENGTH(data),CASE WHEN OCTET_LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_content_records WHERE workspace_key=? AND kind='delivery'", main: planControl("SELECT OCTET_LENGTH(data),CASE WHEN OCTET_LENGTH(data)<=? THEN data ELSE NULL END"+due, 0, 1, 2, 3), run: func(ctx context.Context) error {
			read, err := bounded.BeginDueNotificationDeliveryRead(owner(ctx), w, selection, time.Now())
			read.Close()
			return err
		}},
	}
}

func (f identityPlanFixture) identityRepairProbes(bounded *SQLiteStore, settled bool) []identityProbe {
	var probes []identityProbe
	if !settled {
		for _, target := range []struct{ name, key string }{{"reload", f.key}, {"reload-queued", f.queued}} {
			probes = append(probes, identityProbe{name: target.name, background: true, match: "SELECT w.workspace_id FROM workspace_states w", main: planControl(`SELECT w.workspace_id FROM workspace_states w
			WHERE w.workspace_key=? AND EXISTS(SELECT 1 FROM record_journal_mode WHERE id=1 AND enabled=1)
			AND (EXISTS(SELECT 1 FROM record_journal_coverage WHERE workspace_key=w.workspace_key)
				OR EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=w.workspace_key)
				OR ` + mainPlanMarkers + `)`), run: func(ctx context.Context) error {
				return bounded.repairJournalBeforeReload(ctx, target.key)
			}})
		}
	}
	return append(probes,
		identityProbe{name: "startup", background: true, match: "SELECT EXISTS(SELECT 1 FROM record_journal_coverage)", main: planControl(`SELECT EXISTS(SELECT 1 FROM record_journal_coverage)
		OR EXISTS(SELECT 1 FROM record_journal_dirty)
		OR EXISTS(SELECT 1 FROM workspace_states w WHERE ` + mainPlanMarkers + `)`), run: func(ctx context.Context) error {
			pending, err := f.recordJournalStartupPending(ctx)
			if err == nil && pending == settled {
				return fmt.Errorf("startup pending %t, settled %t", pending, settled)
			}
			return err
		}},
		identityProbe{name: "repair-count", background: true, match: "SELECT COUNT(*) FROM (SELECT workspace_key FROM record_journal_coverage", main: planControl(mainPlanCount), run: func(ctx context.Context) error {
			status, err := f.RecordJournalCaptureStatus(ctx)
			want := 4500
			if settled {
				want = 0
			}
			if err == nil && status.UncoveredWorkspaces != want {
				return fmt.Errorf("uncovered %d, want %d", status.UncoveredWorkspaces, want)
			}
			return err
		}},
		identityProbe{name: "readiness-list", background: true, match: "ORDER BY 1 LIMIT 20", main: planControl(`SELECT workspace_key FROM record_journal_coverage
		UNION SELECT workspace_key FROM record_journal_dirty
		UNION SELECT w.workspace_key FROM workspace_states w WHERE (` + mainPlanMarkers + `) ORDER BY 1 LIMIT 20`), run: func(ctx context.Context) error {
			if settled {
				// Readiness normally omits the list when the count is zero.
				keys, err := f.recordJournalReadinessKeys(ctx)
				if err == nil && len(keys) != 0 {
					return fmt.Errorf("settled readiness returned %d keys", len(keys))
				}
				return err
			}
			return f.boundedMetadataReadiness(ctx, &BoundedMetadataPreparation{})
		}},
		identityProbe{name: "repair-page", background: true, match: "SELECT workspace_key FROM (SELECT workspace_key FROM record_journal_coverage", main: planControl(mainPlanPage), run: func(ctx context.Context) error {
			// Observe the first page only. Never repair unrelated workspaces.
			path, cancel := context.WithCancel(ctx)
			defer cancel()
			observe := ctx.Value(sqlStatementObserverKey{}).(func(string, []any))
			first := true
			path = WithSQLStatementArgsObserverForTesting(path, func(q string, args []any) {
				if !first {
					cancel()
					return
				}
				first = false
				observe(q, args)
			})
			_, err := f.RepairRecordJournalPass(path)
			if path.Err() != nil {
				return ctx.Err()
			}
			return err
		}},
	)
}
