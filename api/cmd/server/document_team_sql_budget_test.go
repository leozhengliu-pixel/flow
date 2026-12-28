package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

var teamSettingsJournalCapture = flag.String("team-settings-journal-capture", "", "required record journal capture for the document and team settings SQL budget test")

func TestDocumentDetailAndTeamSettingsSQLBudget(t *testing.T) {
	t.Setenv("FLOW_SESSION_TOUCH_INTERVAL", "")
	db := newScaleDatabase(t)
	if want := *teamSettingsJournalCapture; want != "" && db.repo.RecordJournalCapture() != want {
		t.Fatalf("record journal capture = %q, want %q", db.repo.RecordJournalCapture(), want)
	}
	seed, found := db.repo.BootstrapFor(db.key)
	if !found {
		t.Fatal("workspace fixture missing")
	}
	owner := seed.Viewer
	member := db.users[slices.IndexFunc(db.users, func(user domain.User) bool { return user.ID != owner.ID })]
	const teamID, docID, previousSlug = "budget-team", "budget-document", "budget-previous-slug"
	const privateTeamID = "budget-parent-0/private"
	const issueTemplateID, hiddenIssueTemplateID, hiddenProjectTemplateID = "budget-issue-template", "budget-hidden-issue-template", "budget-hidden-project-template"
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.document_team_budget", "", nil, func(data *domain.Bootstrap) error {
		parent := ""
		for i := range 10 {
			id := fmt.Sprintf("budget-parent-%d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("BP%d", i)})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: parent, InheritIssueEstimation: parent != "", EstimateType: "fibonacci"}
			parent = id
		}
		data.Teams = append(data.Teams, domain.Team{ID: teamID, Key: "BDG"}, domain.Team{ID: privateTeamID, Key: "BPR", Private: true})
		data.TeamSettings[teamID] = domain.TeamSettings{
			TeamID: teamID, ParentTeamID: parent, InheritIssueEstimation: true, Description: "original",
			DefaultIssueTemplateForMembersID: issueTemplateID, DefaultIssueTemplateForNonMembersID: hiddenIssueTemplateID,
			DefaultProjectTemplateID: hiddenProjectTemplateID,
		}
		data.IssueTemplates = append(data.IssueTemplates,
			domain.IssueTemplate{ID: issueTemplateID, TeamID: teamID, Name: "Visible issue template"},
			domain.IssueTemplate{ID: hiddenIssueTemplateID, VisibilityTeamID: privateTeamID, Name: "Private issue template"},
		)
		data.ProjectTemplates = append(data.ProjectTemplates, domain.ProjectTemplate{ID: hiddenProjectTemplateID, TeamIDs: []string{privateTeamID}, Name: "Private project template"})
		now := time.Now().UTC()
		data.Documents = append(data.Documents,
			domain.Document{ID: "budget-secret", SlugID: previousSlug, TeamIDs: []string{privateTeamID}, Creator: owner},
			domain.Document{ID: docID, SlugID: "budget-current-000000000052", PreviousSlugIDs: []string{previousSlug}, Title: "Selected", Content: "selected body", Creator: owner,
				Permissions: []domain.DocumentPermission{{SubjectType: "workspace", Role: "viewer"}},
				Revisions:   []domain.DocumentRevision{{ID: "budget-revision", Content: "historical body", CreatedAt: now}}},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.SetTeamMembership(t.Context(), db.workspaceID, "budget-parent-0", member.ID, "owner", true); err != nil {
		t.Fatal(err)
	}

	for _, size := range []string{"small", "enlarged"} {
		t.Run(size, func(t *testing.T) {
			if size == "enlarged" {
				if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.document_team_noise", "", nil, func(data *domain.Bootstrap) error {
					body := strings.Repeat("unrelated fixture content ", 256)
					for i := range 100 {
						id := fmt.Sprintf("budget-noise-%d", i)
						data.Documents = append(data.Documents, domain.Document{ID: id, Content: body, Creator: owner})
						data.Projects = append(data.Projects, domain.Project{ID: id, Description: body})
						data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: id, Body: body})
						data.UserSettings[id] = domain.UserSettings{UserID: id, AgentInstructions: body}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, phase := range []string{"warm", "reopened"} {
				t.Run(phase, func(t *testing.T) {
					if phase == "reopened" {
						db.reopen(t)
					}
					repo := db.repo
					service := &server{store: repo, uploadPath: t.TempDir()}
					handler := newHandler(service)
					// Measure request work without asynchronous event deliveries.
					<-service.backgroundWork().stop()
					// Fixture setup can run past the session's activity write interval.
					_, token, err := repo.Login(t.Context(), member.Email, scalePassword)
					if err != nil {
						t.Fatal(err)
					}
					detailPath := "/api/documents/" + previousSlug
					teamPath := "/api/teams/" + teamID + "/settings"
					observe := func(method, path, body string, status int, document bool) *httptest.ResponseRecorder {
						t.Helper()
						return observeDocumentTeamRequest(t, service, handler, db.config.Driver, db.key, token, method, path, body, status, document)
					}
					read := func(path string, document bool, status int) *httptest.ResponseRecorder {
						t.Helper()
						return observe(http.MethodGet, path, "", status, document)
					}
					doc := decodeSettingsRead[domain.Document](t, read(detailPath, true, http.StatusOK))
					if doc.ID != docID || doc.Content != "selected body" || len(doc.Revisions) != 1 || doc.Revisions[0].Content != "historical body" {
						t.Fatal("detail did not return the visible document and its history")
					}
					summary := decodeSettingsRead[scaleDocumentSummary](t, read("/api/documents/stale-000000000052?history=summary", true, http.StatusOK))
					if summary.ID != docID || summary.Content != "selected body" || len(summary.Revisions) != 1 || !summary.Revisions[0].BodyOmitted {
						t.Fatal("summary did not return the current body and revision headers")
					}
					read("/api/documents/budget-secret", true, http.StatusNotFound)
					settings := decodeSettingsRead[domain.TeamSettings](t, read(teamPath, false, http.StatusOK))
					if settings.TeamID != teamID || settings.EstimateType != "fibonacci" {
						t.Fatal("settings did not preserve inheritance")
					}
					if settings.DefaultIssueTemplateForMembersID != issueTemplateID || settings.DefaultIssueTemplateForNonMembersID != "" || settings.DefaultProjectTemplateID != "" {
						t.Fatal("settings did not filter default templates by visibility")
					}
					if phase == "reopened" && settings.Description != size+"-warm" {
						t.Fatalf("reopened settings description = %q", settings.Description)
					}
					observe(http.MethodHead, teamPath, "", http.StatusOK, false)
					observe(http.MethodPatch, "/api/teams/budget-parent-0%2Fprivate/settings", `{"description":"denied"}`, http.StatusForbidden, false)
					description := size + "-" + phase
					patch := fmt.Sprintf(`{"description":%q}`, description)
					head, err := repo.RecordJournalHead(t.Context(), db.workspaceID)
					if err != nil {
						t.Fatal(err)
					}
					versions := make(map[store.RecordKey]string, 2)
					for _, field := range []string{"teamSettings", "teams"} {
						key := store.RecordKey{Kind: field, ID: teamID}
						raw, deleted, err := repo.RecordVersion(t.Context(), db.key, key)
						version, parseErr := strconv.ParseInt(raw, 10, 64)
						if deleted || err != nil || parseErr != nil {
							t.Fatalf("initial %s version = %q, deleted=%t, err=%v", field, raw, deleted, err)
						}
						versions[key] = strconv.FormatInt(version+1, 10)
					}
					counters := metadataFieldCounters(t, db)
					observe(http.MethodPatch, teamPath, patch, http.StatusOK, false)
					// The write counts one change in each of its two fields.
					counters["teamSettings"]++
					counters["teams"]++
					if after := metadataFieldCounters(t, db); !maps.Equal(after, counters) {
						t.Errorf("team PATCH moved field counters to %v, want %v", after, counters)
					}
					assertTeamPatchJournal(t, db, head, versions)
					settings = decodeSettingsRead[domain.TeamSettings](t, read(teamPath, false, http.StatusOK))
					if settings.Description != description {
						t.Fatal("team patch was not published")
					}
					assertTeamPatchCatalog(t, db, teamID)
				})
			}
		})
	}
}

func assertTeamPatchJournal(t *testing.T, db *scaleDatabase, head string, versions map[store.RecordKey]string) {
	t.Helper()
	page, err := db.repo.ReadCommittedChanges(t.Context(), db.workspaceID, head, 2, 16<<10)
	if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != 1 {
		t.Fatalf("team PATCH journal after %s has %d transactions, resync=%t, more=%t, err=%v", head, len(page.Transactions), page.ResyncRequired, page.HasMore, err)
	}
	change := page.Transactions[0]
	for _, record := range change.Records {
		if version, ok := versions[record.Key]; ok && version == record.Version && !record.Deleted {
			delete(versions, record.Key)
		}
	}
	if len(versions) != 0 {
		t.Errorf("team PATCH journal missed versions %v (records %v)", versions, change.Records)
	}
	if _, found, err := db.repo.RecordJournalEventSeqForType(t.Context(), db.workspaceID, change.TxID, "team.settings_updated"); err != nil || !found {
		t.Errorf("team PATCH event missing for %s: %v", change.TxID, err)
	}
}

func metadataFieldCounters(t *testing.T, db *scaleDatabase) map[string]int64 {
	t.Helper()
	rows := db.query(t, "SELECT field,version FROM metadata_field_versions WHERE workspace_key=?", db.key)
	defer rows.Close()
	counters := map[string]int64{}
	for rows.Next() {
		var field string
		var version int64
		if err := rows.Scan(&field, &version); err != nil {
			t.Fatal(err)
		}
		counters[field] = version
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return counters
}

func assertTeamPatchCatalog(t *testing.T, db *scaleDatabase, teamID string) {
	t.Helper()
	rows := db.query(t, `SELECT r.field,r.record_key,r.collection_order,r.data,c.collection_order,c.body_bytes,c.version
		FROM workspace_metadata_records r JOIN metadata_catalog c
		ON c.workspace_key=r.workspace_key AND c.field=r.field AND c.record_key=r.record_key
		WHERE r.workspace_key=? AND r.field IN ('teams','teamSettings')`, db.key)
	defer rows.Close()
	var fields []string
	for rows.Next() {
		var field, id, version string
		var order, catalogOrder, bodyBytes int64
		var raw []byte
		if err := rows.Scan(&field, &id, &order, &raw, &catalogOrder, &bodyBytes, &version); err != nil {
			t.Fatal(err)
		}
		if id != teamID {
			continue
		}
		if digest := fmt.Sprintf("%x", sha256.Sum256(raw)); order != catalogOrder || int64(len(raw)) != bodyBytes || digest != version {
			t.Errorf("catalog %s order/bytes/hash = %d/%d/%s, want %d/%d/%s", field, catalogOrder, bodyBytes, version, order, len(raw), digest)
		}
		fields = append(fields, field)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(fields)
	if !slices.Equal(fields, []string{"teamSettings", "teams"}) {
		t.Fatalf("catalog fields for %s: %v", teamID, fields)
	}
}

func observeDocumentTeamRequest(t *testing.T, s *server, handler http.Handler, dialect, workspace, session, method, path, body string, status int, document bool) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	request.Header.Set("X-Workspace-Key", workspace)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	statements, memberships, writerMemberships, workspaceRoles := 0, 0, 0, 0
	patch := method == http.MethodPatch && status == http.StatusOK
	capture := s.store.RecordJournalCapture()
	checkpointRecovery := s.store.DocumentCheckpointRecoveryEnabled()
	const metadataUpsert = "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)"
	metadataUpserts, batchedUpserts := 0, 0
	cursorUpdates, cursorReads, eventInserts := 0, 0, 0
	request = request.WithContext(store.WithSQLStatementArgsObserverForTesting(request.Context(), func(query string, args []any) {
		statements++
		compact := strings.Join(strings.Fields(query), " ")
		switch {
		case patch && strings.Contains(compact, "FROM team_memberships WHERE workspace_id=? AND user_id=? AND team_id IN (") &&
			strings.Contains(compact, "FROM workspace_memberships WHERE workspace_id=? AND user_id=?"):
			writerMemberships++
		case strings.Contains(compact, "FROM team_memberships WHERE workspace_id=? AND user_id=?"):
			memberships++
		case document && strings.Contains(compact, "LEFT JOIN team_memberships t ON"):
			memberships++
		case strings.Contains(compact, "FROM workspace_memberships WHERE workspace_id=? AND user_id=?"), document && strings.Contains(compact, "LEFT JOIN workspace_memberships m ON m.workspace_id=? AND m.user_id=?"):
			workspaceRoles++
		case strings.Contains(compact, "FROM auth_sessions s LEFT JOIN auth_users u ON u.id=s.user_id WHERE s.token_hash=?"), strings.Contains(compact, "FROM auth_sessions WHERE token_hash=?"), strings.Contains(compact, "FROM auth_users WHERE id=?"),
			strings.Contains(compact, "FROM auth_session_security WHERE token_hash=?"), strings.Contains(compact, "r.field='identityProviders'"):
		case document && strings.Contains(compact, "FROM auth_sessions s JOIN auth_users u ON u.id=s.user_id WHERE s.token_hash=?"):
		case document && (strings.Contains(compact, "FROM workspace_states CROSS JOIN record_journal_mode") || strings.Contains(compact, "FROM team_default_favorites d")):
		case document && checkpointRecovery && (compact == "SELECT 1 FROM document_checkpoints WHERE workspace_key=? LIMIT 1" ||
			compact == "SELECT workspace_key,document_id,receipt,sequence_no,total_bytes,first_at,updated_at,retry_at FROM document_checkpoints WHERE workspace_key=? AND document_id=? ORDER BY sequence_no DESC LIMIT 1"):
		case patch && strings.HasPrefix(compact, metadataUpsert):
			metadataUpserts++
			if strings.HasPrefix(compact, metadataUpsert+",(?,?,?,?,?) ON CONFLICT(") {
				batchedUpserts++
			}
		case patch && dialect == "sqlite" && compact == "UPDATE workspace_event_seq SET head=head+? WHERE workspace_id=?":
			cursorUpdates++
			if len(args) != 2 || args[0] != 1 {
				t.Error("team PATCH must reserve exactly one event cursor")
			}
		case patch && strings.HasPrefix(compact, "SELECT head FROM workspace_event_seq WHERE workspace_id=?"):
			cursorReads++
		case patch && strings.HasPrefix(compact, "INSERT INTO domain_events("):
			eventInserts++
		case patch && teamSettingsPatchStatement(compact, dialect):
		case patch && capture == store.RecordJournalCaptureApplication && applicationTeamSettingsPatchStatement(compact):
		default:
			t.Errorf("%s %s accessed unrelated SQL: %s", method, path, compact)
		}
	}))
	clones, decodes, work := store.WorkspaceMetadataClonesForTesting(), s.store.WorkspaceMetadataDecodes(), s.store.MetadataWorkUsedForTesting()
	projection, coldProjection := s.projectionGate.served.Load(), s.coldGate().served.Load()
	coldSlots := store.ColdSlotAcquisitionsForTesting()
	coldFields := store.ColdDecodeCacheStatsForTesting()["fieldDecodes"]
	_, fullPublications, _ := store.ColdPublishCountsForTesting()
	publicationFields := store.ColdPublishFieldPlansForTesting()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != status {
		t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, status)
	}
	budget := 6 // Cookie authentication, sign-in policy, workspace role and team grants.
	if dialect == "sqlite" {
		budget++ // Separate session and profile.
	} else if document {
		budget -= 2 // Duration, workspace role and sign-in evidence share one read.
	}
	if document {
		budget += 3 // Installed generation and epoch checks, selected default favorite.
		if checkpointRecovery {
			budget += 2 // Probe the selected receipt and the workspace's pending checkpoints.
		}
		if status == http.StatusOK {
			budget += 2 // Recheck the session and account together, then the policy epoch.
		}
	}
	wantColdSlots := int64(0)
	wantWriterMemberships := 0
	if patch {
		wantWriterMemberships = 1
		// SQLite flushes the journal and catalog in one SQL statement.
		// PostgreSQL and MySQL flush the two changed records separately.
		// MySQL also sequences events and clears capture state in separate statements.
		budget = 24
		switch dialect {
		case "postgres", "postgresql":
			budget = 50
		case "mysql":
			budget = 61
		}
		budget += 28 // Includes publication and validation of the installed generation.
		wantColdSlots = 1
		if dialect == "sqlite" && (cursorUpdates != 1 || cursorReads != 1 || eventInserts != 1) {
			t.Errorf("team PATCH used %d cursor updates, %d head reads and %d event inserts, want one each", cursorUpdates, cursorReads, eventInserts)
		}
		if capture == store.RecordJournalCaptureApplication && (metadataUpserts != 1 || batchedUpserts != 1) {
			t.Errorf("%s %s used %d metadata upserts (%d batched), want one batched upsert", method, path, metadataUpserts, batchedUpserts)
		}
		t.Logf("%s %s used %d SQL statements on %s with %s capture (budget %d)", method, path, statements, dialect, capture, budget)
	}
	if statements > budget || memberships != 1 || workspaceRoles != 1 || writerMemberships != wantWriterMemberships {
		t.Errorf("%s %s used %d statements (budget %d), %d workspace roles (want 1), %d team grants queries (want 1) and %d scoped writer checks (want %d)", method, path, statements, budget, workspaceRoles, memberships, writerMemberships, wantWriterMemberships)
	}
	if clones, decodes, workDelta := store.WorkspaceMetadataClonesForTesting()-clones, s.store.WorkspaceMetadataDecodes()-decodes, s.store.MetadataWorkUsedForTesting()-work; clones != 0 || decodes != 0 || workDelta != 0 {
		t.Errorf("%s %s changed workspace cost counters: clones=%d full decodes=%d work=%d", method, path, clones, decodes, workDelta)
	}
	if s.projectionGate.served.Load() != projection || s.coldGate().served.Load() != coldProjection {
		t.Errorf("%s %s acquired a workspace projection slot", method, path)
	}
	if got := store.ColdSlotAcquisitionsForTesting() - coldSlots; got != wantColdSlots {
		t.Errorf("%s %s acquired %d COLD slots, want %d", method, path, got, wantColdSlots)
	}
	if got := store.ColdDecodeCacheStatsForTesting()["fieldDecodes"] - coldFields; got > 9*wantColdSlots {
		t.Errorf("%s %s decoded %d COLD fields, want at most %d", method, path, got, 9*wantColdSlots)
	}
	if _, full, _ := store.ColdPublishCountsForTesting(); full != fullPublications {
		t.Errorf("%s %s republished the workspace in full", method, path)
	}
	for field, counts := range store.ColdPublishFieldPlansForTesting() {
		if counts != publicationFields[field] && !slices.Contains([]string{"teams", "teamSettings", "cycleSettings"}, field) {
			t.Errorf("%s %s republished unrelated field %s", method, path, field)
		}
	}
	return w
}

func applicationTeamSettingsPatchStatement(query string) bool {
	switch query {
	case "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES (?,?,?,1,?),(?,?,?,1,?) ON DUPLICATE KEY UPDATE version=version+1,deleted=VALUES(deleted)",
		"INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES (?,?,?,?,?),(?,?,?,?,?) ON DUPLICATE KEY UPDATE source=VALUES(source)",
		"INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES (?,1) ON DUPLICATE KEY UPDATE epoch=epoch+1",
		// The versions of the two written fields (metadataFieldCounters).
		"INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES (?,?,?),(?,?,?) ON DUPLICATE KEY UPDATE version=version+VALUES(version)",
		"INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES (?,?,?) ON DUPLICATE KEY UPDATE tx_id=VALUES(tx_id)":
		return true
	}
	// Capture probes the two keys, locks their preimages, and reads them back.
	const keys = " FROM workspace_metadata_records t WHERE (t.workspace_key,t.field,t.record_key) IN ((?,?,?),(?,?,?))"
	return strings.HasPrefix(query, "SELECT t.workspace_key,t.field,t.record_key,t.workspace_key,t.field,t.record_key,SHA2(") &&
		(strings.HasSuffix(query, keys) || strings.HasSuffix(query, keys+" FOR UPDATE"))
}

func teamSettingsPatchStatement(query, dialect string) bool {
	// A serving write's publication validates journal authority before
	// admitting the installed generation. The write kept the catalog
	// collections current itself, so no catalog audit runs.
	if strings.HasPrefix(query, "SELECT CASE WHEN EXISTS(SELECT 1 FROM record_journal_coverage WHERE workspace_key=?) OR EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=? AND (?='' OR tx_id<>?)) OR NOT EXISTS(SELECT 1 FROM record_journal_mode WHERE id=1 AND enabled=1) THEN 1 ELSE 0 END") {
		return true
	}
	// Record-fenced publication takes its field versions, epoch and head in
	// one read, and marks whether that head is settled. No additional
	// metadata bodies are allowed.
	if query == "SELECT field,version,0,0 FROM metadata_field_versions WHERE workspace_key=? UNION ALL SELECT NULL,h.head,CASE WHEN h.head>=0 AND h.pruned<=h.head AND NOT EXISTS (SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL) THEN 1 ELSE 2 END, COALESCE((SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?),0) FROM workspace_record_journal_heads h WHERE h.workspace_id=?" {
		return true
	}
	// Cold publication validates the collection manifest using only index
	// keys. MySQL's covering-index hint leaves the query's scope the same.
	table := "workspace_metadata_records"
	if dialect == "mysql" {
		table += " FORCE INDEX (workspace_metadata_order_idx)"
	}
	if fields, ok := strings.CutPrefix(query, "SELECT field FROM "+table+" WHERE workspace_key=? AND NOT (field IN ("); ok {
		fields, ok = strings.CutSuffix(fields, ")) LIMIT 1")
		return ok && fields == strings.Repeat("?,", len(fields)/2)+"?"
	}
	for _, prefix := range []string{
		"SELECT payload FROM chat_integrations WHERE workspace_key=? LIMIT 2",
		"SELECT json_extract(data, '$._flowCollections.teamSettings')",
		"SELECT json_extract(data, '$._flowCollections.teams')",
		"SELECT record_key,data,collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key IN",
		"SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?",
		"INSERT INTO workspace_metadata_records(",
		"INSERT INTO account_state(",
		"INSERT INTO record_journal_commit_v3(",
		"SELECT (SELECT COUNT(*) FROM record_journal_coverage WHERE workspace_key=?)+(SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?",
		"INSERT INTO metadata_catalog_collections(workspace_key,field,last_record_key,started,phase,omissions,digest,revision)",
		"SELECT workspace_id,(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions",
		"SELECT enabled,capturing,generation FROM record_journal_mode WHERE id=1",
		"SELECT LENGTH(CAST(data AS BLOB)),CASE WHEN LENGTH(CAST(data AS BLOB))<=? THEN data ELSE NULL END FROM workspace_states",
		"SELECT r.field,r.record_key,r.collection_order,COALESCE(v.version,-1)",
		"SELECT LENGTH(CAST(data AS BLOB)),CASE WHEN LENGTH(CAST(data AS BLOB))<=? THEN CAST(data AS BLOB) ELSE NULL END FROM workspace_metadata_records",
		"SELECT MAX(LENGTH(CAST(record_key AS BLOB))) FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
		"SELECT record_key,collection_order,LENGTH(CAST(data AS BLOB))",
		"SELECT record_key,CASE WHEN typeof(record_key)='blob' THEN 1 ELSE 0 END,CASE WHEN LENGTH(CAST(data AS BLOB))<=? THEN data END FROM workspace_metadata_records",
		"SELECT COALESCE(MAX(head),0) FROM workspace_record_journal_heads WHERE workspace_id=?",
	} {
		if strings.HasPrefix(query, prefix) {
			return true
		}
	}
	if dialect != "sqlite" {
		return portableTeamSettingsPatchStatement(query, dialect)
	}
	return strings.HasPrefix(query, "WITH keys AS MATERIALIZED ( SELECT workspace_key,field,record_key FROM record_journal_dirty ") &&
		strings.Contains(query, ") INSERT INTO metadata_catalog_collections(workspace_key,field,last_record_key,started,phase,omissions,digest,revision)")
}

func teamPatchNumberingRead(query string) bool {
	const prefix = "SELECT (SELECT COUNT(*) FROM domain_events WHERE seq IS NULL AND id IN ("
	const middle = "))+(SELECT COUNT(*) FROM record_journal WHERE seq IS NULL AND id IN ("
	ids, rest, ok := strings.Cut(strings.TrimPrefix(query, prefix), middle)
	if !ok || !strings.HasPrefix(query, prefix) || len(ids) == 0 || len(ids) > 999 || rest != ids+"))" {
		return false
	}
	return ids == "?"+strings.Repeat(",?", len(ids)/2)
}

func TestTeamPatchNumberingRead(t *testing.T) {
	const query = "SELECT (SELECT COUNT(*) FROM domain_events WHERE seq IS NULL AND id IN (?,?))+(SELECT COUNT(*) FROM record_journal WHERE seq IS NULL AND id IN (?,?))"
	if !portableTeamSettingsPatchStatement(query, "mysql") || portableTeamSettingsPatchStatement(query, "postgres") ||
		teamPatchNumberingRead(query+" OR 1=1") || teamPatchNumberingRead(strings.Replace(query, "?,?", "?", 1)) ||
		teamPatchNumberingRead(strings.ReplaceAll(query, "?,?", "1,2")) ||
		teamPatchNumberingRead(strings.ReplaceAll(query, "?,?", "?"+strings.Repeat(",?", 500))) {
		t.Fatal("expected only bounded, equal placeholder lists in the MySQL numbering read")
	}
}

func portableTeamSettingsPatchStatement(query, dialect string) bool {
	if dialect == "mysql" && teamPatchNumberingRead(query) {
		return true
	}
	// Ordered policy reservations and the bounded, joined journal page.
	switch query {
	case "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,0) ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version",
		"SELECT d.workspace_key,d.field,d.record_key,d.source,v.version,v.deleted FROM record_journal_dirty d LEFT JOIN record_versions v ON v.workspace_key=d.workspace_key AND v.field=d.field AND v.record_key=d.record_key WHERE d.tx_id=? ORDER BY d.workspace_key,d.field,d.record_key LIMIT 128":
		return true
	case "DELETE FROM record_journal_dirty WHERE tx_id=?":
		return dialect == "postgres" || dialect == "postgresql"
	case "DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE d.tx_id=?":
		return dialect == "mysql"
	}
	// Journal flushes, bounded publication and scoped collection markers.
	for _, prefix := range []string{
		"SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key IN (",
		"SELECT last_workspace_key,viewer FROM account_state WHERE id=1",
		"SELECT enabled FROM record_journal_mode WHERE id=1",
		"SELECT workspace_key,field,record_key,source FROM record_journal_dirty WHERE tx_id=?",
		"SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?",
		"UPDATE metadata_catalog_collections SET revision=? WHERE workspace_key=? AND field=?",
		"UPDATE metadata_catalog_collections SET omissions=omissions+? WHERE workspace_key=? AND field=?",
		"SELECT omitted FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?",
		"SELECT LENGTH(data),collection_order,SUBSTR(data,1,64) FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?",
		"SELECT SUBSTR(data,?,?) FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?",
		"INSERT INTO metadata_catalog(workspace_key,field,record_key,collection_order,version,body_bytes,summary,omitted,created_at,updated_at,archived)",
		"DELETE FROM metadata_catalog_relations WHERE workspace_key=? AND field=? AND record_key IN (",
		"INSERT INTO metadata_catalog_relations(workspace_key,field,record_key,relation,value_hash,value)",
		"DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=? AND field=? AND record_key=?",
		"SELECT p.event_id,w.workspace_key FROM record_journal_event_pending p JOIN workspace_states w ON w.workspace_id=",
		"SELECT workspace_id FROM workspace_states WHERE workspace_key=?",
		"SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=",
		"INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at)",
		"INSERT INTO record_journal_events(event_id,journal_id,workspace_id)",
		"DELETE FROM record_journal_event_pending WHERE tx_id=?",
		"SELECT 1 FROM document_checkpoints LIMIT 1",
		"SELECT LENGTH(r.data),r.collection_order, CASE WHEN LENGTH(r.data)<=4096 THEN r.data ELSE SUBSTR(r.data,1,64) END,COALESCE(c.omitted,0) FROM workspace_metadata_records r LEFT JOIN metadata_catalog c",
		"SELECT LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?",
		"SELECT LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?",
	} {
		if strings.HasPrefix(query, prefix) {
			return true
		}
	}
	var prefixes []string
	switch dialect {
	case "postgres", "postgresql":
		prefixes = []string{
			"SELECT (flow_utf8(data)::jsonb #>> '{_flowCollections,teamSettings}'),",
			"SELECT (flow_utf8(data)::jsonb #>> '{_flowCollections,teams}'),",
			"SELECT MAX(OCTET_LENGTH(record_key)) FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
			"SELECT record_key,collection_order,OCTET_LENGTH(data),0 FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
			"SELECT record_key,0,CASE WHEN OCTET_LENGTH(data)<=? THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
			"SELECT pg_advisory_xact_lock(?,?)",
			"WITH queued AS MATERIALIZED ( SELECT order_id,event_id FROM domain_event_sequencing WHERE workspace_id=?",
		}
	case "mysql":
		prefixes = []string{
			"SELECT NOT EXISTS(SELECT 1 FROM metadata_catalog_collections WHERE workspace_key=? AND field=?) AND EXISTS(SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field=?)",
			"SELECT p.workspace_key,p.document_id FROM document_checkpoints p JOIN (SELECT workspace_key,record_key FROM record_journal_dirty WHERE tx_id=? AND field='documents')",
			"SELECT NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4), '$._flowCollections.teamSettings')),",
			"SELECT NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4), '$._flowCollections.teams')),",
			"SELECT MAX(LENGTH(record_key)) FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
			"SELECT record_key,collection_order,LENGTH(data),0 FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
			"SELECT record_key,0,CASE WHEN LENGTH(data)<=? THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
			"DELETE FROM record_journal_active WHERE tx_id=?",
			"SET @flow_record_tx=''",
			"SELECT COUNT(*) FROM domain_events WHERE seq IS NULL AND id IN (",
			"SELECT COUNT(*) FROM record_journal WHERE seq IS NULL AND id IN (",
			"SELECT q.order_id,q.event_id,e.id,e.seq,j.id,j.seq FROM domain_event_sequencing q",
			"UPDATE domain_events SET seq=CASE id WHEN ? THEN CAST(? AS SIGNED) END WHERE seq IS NULL AND id IN (",
			"UPDATE workspace_event_seq SET head=? WHERE workspace_id=?",
			"DELETE FROM domain_event_sequencing WHERE order_id IN (",
			"INSERT INTO workspace_record_journal_heads(workspace_id,head,pruned)",
			"SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?",
			"UPDATE record_journal SET seq=? WHERE id=? AND seq IS NULL",
		}
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(query, prefix) {
			return true
		}
	}
	return false
}
