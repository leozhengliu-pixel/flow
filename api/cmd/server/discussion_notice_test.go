package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type discussionSize struct {
	recipients, replies int
	suffix              string
	deletedReply        bool
	fresh, status       bool
	statusPressure      bool
}

func (s discussionSize) issue() string {
	return fmt.Sprintf("issue_discussion_%d_%d", s.recipients, s.replies) + s.suffix
}

func discussionFixture(t *testing.T, sizes []discussionSize, large bool) (scalePlatformFixture, scaleDB) {
	t.Helper()
	useProductionAggregateLookups(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	// writeRetryRule requires a coordinator for discussion writes. Exercise
	// the same admitted writer for create, edit and resolve.
	service := newDiscussionServer(t, cfg)
	repo := service.store
	host := httptest.NewServer(newTestHandler(t, service))
	t.Cleanup(host.Close)
	f := scaleCreateFixture(t, repo, service, host)
	db := replayLimitDB(t, &scaleDatabase{config: cfg, repo: repo})
	t.Cleanup(func() { _ = db.Close() })
	ctx, ws, team := t.Context(), f.data.Workspace, f.data.Teams[0]
	people, projects, issues := 0, 1, len(sizes)
	for _, size := range sizes {
		people = max(people, size.recipients)
	}
	if large {
		people, projects, issues = max(799, people), 2500, 20000
	}
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, people)
	members, err := repo.ListMembers(ctx, ws.ID)
	if err != nil || len(members) != people+1 {
		t.Fatalf("members=%d: %v", len(members), err)
	}
	at := time.Now().UTC().Add(-time.Minute)
	var ids []string
	links := scaleInserter{t: t, db: db, prefix: "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin)", columns: 6}
	for _, m := range members {
		if m.User.ID != f.data.Viewer.ID {
			ids = append(ids, m.User.ID)
			links.add(ws.ID, team.ID, m.User.ID, "member", at.Format(time.RFC3339Nano), domain.TeamMemberOriginInvitation)
		}
	}
	links.flush()
	for {
		more, err := repo.RepairRecordJournal(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	makeIssue := func(i int, id string) domain.Issue {
		return domain.Issue{ID: id, Number: i + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Title: id, Version: 1,
			Team: team, State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
	}
	seed := workspaceFixtureContext(store.ContextWithActor(ctx, f.data.Viewer))
	err = repo.MutateWorkspace(seed, ws.URLKey, "test.discussion_seed", "", nil, func(d *domain.Bootstrap) error {
		d.Members, d.Users = members, nil
		d.NotificationPreferences = map[string]domain.NotificationPreferences{}
		channel := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": true}}
		for _, size := range sizes {
			if size.status {
				channel.Categories["statusChanges"] = true
			}
		}
		for _, m := range members {
			id := m.User.ID
			d.Users = append(d.Users, m.User)
			d.NotificationPreferences[id] = domain.NotificationPreferences{UserID: id, Inbox: channel, Desktop: channel, Chat: &channel, EmailFormat: "immediate", UpdatedAt: at}
		}
		d.Projects = make([]domain.Project, projects)
		for i := range d.Projects {
			id := fmt.Sprintf("project_discussion_%d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{team.ID}, Status: d.ProjectStatuses[0]}
		}
		d.Comments = map[string][]domain.Comment{}
		d.Issues = nil
		for i, size := range sizes {
			id := size.issue()
			issue := makeIssue(i, id)
			if size.status {
				issue.State = *firstStateOfType(d, team.ID, "unstarted")
				issue.CreatedAt = at.Add(-time.Hour)
			}
			issue.SubscriberIDs = slices.Clone(ids[:size.recipients])
			d.Issues = append(d.Issues, issue)
			root := id + "_root"
			d.Comments[id] = []domain.Comment{{ID: root, Version: 1, Body: "Original", User: f.data.Viewer, CreatedAt: at}}
			for j := range size.replies {
				reply := domain.Comment{ID: fmt.Sprintf("%s_%04d", id, j), Version: 1, ParentID: &root, Body: "Reply", User: f.data.Viewer, CreatedAt: at}
				if size.deletedReply && j == 0 {
					reply.User = domain.User{ID: id + "_author", Deleted: true}
					d.Users = append(d.Users, reply.User)
				}
				d.Comments[id] = append(d.Comments[id], reply)
			}
			if size.fresh {
				continue
			}
			for j, user := range issue.SubscriberIDs {
				n := fmt.Sprintf("notice_%s_%04d", id, j)
				d.Notifications = append(d.Notifications, domain.Notification{ID: n, IssueID: id, RecipientID: user, Type: "comment", Category: "comments",
					GroupKey: user + ":" + id + ":comments", OccurrenceCount: 1, Actor: f.data.Viewer, CommentID: root, CreatedAt: at, UpdatedAt: at})
				if size.status {
					item := &d.Notifications[len(d.Notifications)-1]
					item.Type, item.Category, item.GroupKey = "activity", "statusChanges", user+":"+id+":statusChanges"
					item.CommentID, item.SourceType, item.SourceID, item.ActivityID = "", "activity", n, n
				}
				for _, ch := range []string{"desktop", "chat"} {
					d.NotificationDeliveries = append(d.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery_" + n + "_" + ch,
						NotificationID: n, RecipientID: user, Channel: ch, Status: "pending", CreatedAt: at, UpdatedAt: at})
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for start := len(sizes); start < issues; start += 1000 {
		batch := make([]domain.Issue, min(1000, issues-start))
		for j := range batch {
			i := start + j
			batch[j] = makeIssue(i, fmt.Sprintf("issue_other_%05d", i))
			project := fmt.Sprintf("project_discussion_%d", i%projects)
			batch[j].Project = &domain.ProjectSummary{ID: project, Name: project}
		}
		if err := repo.ImportIssues(seed, ws.URLKey, batch); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := repo.PrepareBoundedMetadata(ctx); err != nil || !p.Ready || !repo.RecordJournalReady() {
		t.Fatalf("prepare: ready=%t err=%v", p.Ready, err)
	}
	if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	if db.driver == "postgres" {
		for _, table := range []string{"issue_records", "workspace_content_records", "workspace_metadata_records", "workspace_memberships", "team_memberships", "record_versions"} {
			if _, err := db.Exec("ANALYZE " + table); err != nil {
				t.Fatal(err)
			}
		}
	}
	return f, db
}

type discussionSample struct {
	wall, held                                    time.Duration
	tx, sql, notices, deliveries, children, order int
	history, references, comments, subscriptions  int
	probes, points, ranges, tails                 int
	inboxWrites, inboxRows, versionLocks          int
	inboxCapture, lengthPages                     int
	response                                      json.RawMessage
	keys                                          []string
	times                                         map[string]time.Duration
	statements                                    map[string]int
}

// Only the capture statements immediately around an existing inbox page
// belong to that page. Other writers also update versions and dirty keys.
func statusInboxCaptureSQL(rows int) [5]string {
	tuples := func(tuple string) string { return strings.TrimSuffix(strings.Repeat(tuple+",", rows), ",") }
	const columns = "t.workspace_key,t.kind,t.resource_id,t.id,t.workspace_key," +
		"CASE t.kind WHEN 'comment' THEN 'comments' WHEN 'activity' THEN 'activities' WHEN 'notification' THEN 'notifications' WHEN 'delivery' THEN 'notificationDeliveries' ELSE t.kind END," +
		"REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(CONCAT('[',JSON_QUOTE(t.resource_id),',',JSON_QUOTE(t.id),']'),'<',CONCAT(CHAR(92),'u003c')),'>',CONCAT(CHAR(92),'u003e')),'&',CONCAT(CHAR(92),'u0026')),CONVERT(0xE280A8 USING utf8mb4),CONCAT(CHAR(92),'u2028')),CONVERT(0xE280A9 USING utf8mb4),CONCAT(CHAR(92),'u2029'))," +
		"SHA2(CONCAT_WS('|',t.status,t.next_attempt_at,t.owner_id,t.record_version,t.data),256),'',''"
	read := "SELECT " + columns + " FROM workspace_content_records t WHERE (t.workspace_key,t.kind,t.resource_id,t.id) IN (" + tuples("(?,?,?,?)") + ")"
	return [5]string{
		read, read + " FOR UPDATE", read + " FOR UPDATE",
		"INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES " + tuples("(?,?,?,1,?)") + " ON DUPLICATE KEY UPDATE version=version+1,deleted=VALUES(deleted)",
		"INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES " + tuples("(?,?,?,?,?)") + " ON DUPLICATE KEY UPDATE source=VALUES(source)",
	}
}

func discussionRequest(t *testing.T, f scalePlatformFixture, rec *telemetry.Recorder, driver string, size discussionSize, op string, sample int) discussionSample {
	t.Helper()
	id := size.issue()
	method, path, status := "POST", "/api/issues/"+id+"/comments", http.StatusCreated
	body := fmt.Sprintf(`{"body":"Message %d"}`, sample)
	var target string
	if op == "status" {
		method, path, status = "PATCH", "/api/issues/"+id, http.StatusOK
		// Neither target is the initial state. Merging successive activity
		// records therefore always leaves a status change on the timeline.
		state := []string{"started", "completed"}[sample%2]
		target = firstStateOfType(&f.data, f.data.Teams[0].ID, state).ID
		body = fmt.Sprintf(`{"stateId":%q,"expectedVersion":%d}`, target, sample+1)
	} else if op != "create" {
		method, path, status = "PATCH", path+"/"+id+"_root", http.StatusOK
		switch op {
		case "delete":
			method, body, status = "DELETE", "", http.StatusNoContent
		case "reaction":
			method, path, body = "POST", path+"/reactions", `{"emoji":"like"}`
		case "structured":
			// An explicit empty document keeps the full inputs but serializes
			// exactly like a plain replacement in the row, response and event.
			body = fmt.Sprintf(`{"body":"Message %d","bodyData":{}}`, sample)
		case "resolve":
			body = `{"resolved":true}`
		}
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header = scaleSmallReadRequest(f, path).Header
	r.Header.Set("Content-Type", "application/json")
	var starts atomic.Int64
	ctx := store.WithSQLTransactionCountForTesting(t.Context(), &starts)
	result := discussionSample{times: map[string]time.Duration{}}
	var stages reflect.Value
	if rec != nil {
		result.statements = map[string]int{}
		ctx = rec.BeginRequest(ctx, path, method)
		stages = reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	}
	elapsed := func(stage telemetry.Stage) time.Duration {
		if rec == nil {
			return 0
		}
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	var mu sync.Mutex
	var acquired, committed time.Time
	var previous time.Duration
	group := "other"
	var writer, grouped bool
	var orderKinds []string
	var parents int
	finish := func() {
		total := elapsed(telemetry.SQL)
		result.times[group] += total - previous
		previous = total
	}
	// The next statement follows the drained issue header lock. SQLite
	// has no issue row lock. Leave its commit path alone and report zero.
	timeLock := rec != nil && driver != "sqlite"
	if timeLock {
		restore := f.repository.SetObservedCommitAnswerForTesting(func() error {
			mu.Lock()
			defer mu.Unlock()
			if !acquired.IsZero() && committed.IsZero() {
				committed = time.Now()
			}
			return nil
		})
		defer restore()
	}
	var releasePressure func()
	application := op == "status" && !size.fresh && f.repository.RecordJournalCapture() == store.RecordJournalCaptureApplication
	var statements []string
	type inboxPage struct{ index, rows int }
	var pages []inboxPage
	var captureReads int
	defer func() {
		if releasePressure != nil {
			releasePressure()
		}
	}()
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		if group == "issueLock" {
			acquired = time.Now()
		}
		finish()
		result.sql++
		if application {
			statements = append(statements, q)
			if len(args) >= 4 && (args[1] == "notification" || args[1] == "delivery") && strings.HasPrefix(q, "SELECT t.workspace_key,t.kind,") {
				want := statusInboxCaptureSQL(len(args) / 4)
				if q == want[0] || q == want[1] {
					captureReads++
				}
			}
		}
		if strings.HasPrefix(q, "INSERT INTO workspace_content_records(") && len(args) >= 10 && (args[1] == "notification" || args[1] == "delivery") {
			if application {
				pages = append(pages, inboxPage{len(statements) - 1, len(args) / 10})
			}
			result.inboxWrites++
			result.inboxRows += len(args) / 10
		}
		if strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") &&
			len(args) >= 4 && (args[len(args)-3] == "notification" || args[len(args)-3] == "delivery") {
			result.probes++
		}
		if strings.HasPrefix(q, "DELETE ") && strings.Contains(q, "FROM record_journal_dirty ") {
			switch {
			case strings.Contains(q, "record_key>=? AND record_key<=?"):
				result.ranges++
			case strings.Contains(q, "record_key=?"):
				result.points++
			case len(args) == 1:
				result.tails++
			}
		}
		if writer {
			switch {
			case strings.HasPrefix(q, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions'"):
				result.subscriptions++
			case strings.HasPrefix(q, "SELECT field,record_key,data FROM workspace_metadata_records "):
				result.references++
			case strings.HasPrefix(q, "SELECT 0 AS ordinal,") && len(args) >= 5:
				switch args[2] {
				case "comment":
					result.comments += len(args) / 5
				case "delivery", "notification":
					result.history++
				}
			case strings.Contains(q, " FROM workspace_content_records ") && (strings.Contains(q, "kind='notification'") || strings.Contains(q, "kind='delivery'")):
				result.history++
			}
		}
		group = "other"
		switch {
		case op == "status" && strings.HasPrefix(q, "SELECT id,data FROM issue_records ") && strings.Contains(q, " ORDER BY ") && (driver == "sqlite" || strings.HasSuffix(q, " FOR UPDATE")):
			writer = true
			group = "issueLock"
		case op == "status" && strings.HasPrefix(q, "SELECT id,data") && strings.Contains(q, " FROM workspace_content_records ") && strings.Contains(q, "AND kind=? AND resource_id=? AND id IN ("):
			if driver != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
				t.Error("missing inbox lock")
			}
			if strings.Contains(q, "record_version") {
				result.versionLocks++
			}
			switch args[1] {
			case "notification":
				group = "notificationLock"
				result.notices++
				if size.statusPressure && releasePressure == nil {
					// Both cache reservations now belong to the writer.
					repo := f.repository
					var err error
					releasePressure, err = repo.HoldMetadataWorkForTesting(repo.MetadataWorkLimitForTesting() - repo.MetadataWorkUsedForTesting() - (64 << 10))
					if err != nil {
						t.Fatal(err)
					}
				}
			case "delivery":
				group = "deliveryLock"
				result.deliveries++
			default:
				t.Errorf("unexpected lock %v", args[1])
			}
		case op == "status" && strings.HasPrefix(q, "SELECT MAX(") && strings.Contains(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id IN ("):
			group = "inboxLength"
			result.lengthPages++
		case op == "status" && strings.HasSuffix(q, " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") && (args[len(args)-3] == "notification" || args[len(args)-3] == "delivery"):
			group = "inboxLength"
			if strings.Contains(q, "record_version") {
				group = "inboxBody"
			}
		case (op == "status" || size.fresh) && strings.HasPrefix(q, "INSERT INTO workspace_content_records(") && (args[1] == "notification" || args[1] == "delivery"):
			group = "inboxWrite"
			if releasePressure != nil && result.inboxRows == 3*size.recipients {
				releasePressure()
				releasePressure = nil
			}
		case strings.Contains(q, "_flowCollections") && strings.HasSuffix(q, " FROM workspace_states WHERE workspace_key=?"):
			// discussionWriteInputs.checkCollections precedes the issue lock.
			writer = true
			group = "metadata"
		case writer && strings.Contains(q, "ELSE NULL END,collection_order,") && strings.Contains(q, " FROM issue_records ") && (driver == "sqlite" || strings.HasSuffix(q, " FOR UPDATE")):
			group = "issueLock"
		case strings.HasPrefix(q, "SELECT COUNT(*),") && strings.Contains(q, " FROM workspace_content_records ") && strings.Contains(q, "kind='comment'") && strings.Contains(q, "parent_id="):
			group = "frontier"
			result.children++
			// Single parents and UNION arms each bind one parent. The earlier
			// joined frontier bound one parent_key per queue position.
			parents += strings.Count(q, "parent_id=?") + strings.Count(q, " AS parent_key")
		case strings.HasPrefix(q, "SELECT 1 FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=? AND data=?"),
			strings.HasPrefix(q, "SELECT id FROM workspace_content_records ") && strings.Contains(q, "CASE id WHEN"):
			if len(args) < 5 || driver != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
				t.Errorf("%s %s invalid discussion lock with %d arguments", driver, op, len(args))
				return
			}
			group = args[1].(string)
			switch group {
			case "delivery":
				result.deliveries++
			case "notification":
				result.notices++
			default:
				t.Errorf("%s unexpected discussion lock kind %q", op, group)
				return
			}
			count := 1
			if strings.Contains(q, "CASE id WHEN") {
				grouped = true
				count = strings.Count(q, " WHEN ? THEN data=?")
				if count == 0 || len(args) != 3+3*count {
					t.Errorf("%s %s lock has %d comparisons and %d arguments", op, group, count, len(args))
					return
				}
			}
			for _, key := range args[3 : 3+count] {
				result.keys = append(result.keys, group+"/"+key.(string))
			}
		case strings.HasPrefix(q, "SELECT id FROM workspace_content_records FORCE INDEX (PRIMARY) WHERE workspace_key=? AND kind=? AND resource_id=? AND ") && strings.Contains(q, " ORDER BY id") && !strings.Contains(q, " FOR UPDATE"):
			group = "mysqlOrder"
			result.order++
			orderKinds = append(orderKinds, args[1].(string))
		case strings.Contains(q, "workspace_content_records"):
			group = "content"
		case strings.Contains(q, "record_journal"):
			group = "journal"
		case strings.Contains(q, "workspace_metadata_records"):
			group = "metadata"
		case op == "status" && strings.HasPrefix(q, "SELECT 'member' AS kind,m.user_id AS a,"):
			group = "subscriberMemberships"
		}
		if rec != nil {
			result.statements[group]++
		}
	})
	w, start := httptest.NewRecorder(), time.Now()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	mu.Lock()
	defer mu.Unlock()
	finish()
	result.wall, result.tx = wall, int(starts.Load())
	if timeLock {
		result.held = committed.Sub(acquired)
	}
	if rec != nil {
		rec.EndRequest(ctx, w.Code, false, 0)
		wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait)
		begin, commit := elapsed(telemetry.SQLBegin), elapsed(telemetry.CommitSQL)
		result.times["begin"], result.times["commit"], result.times["queue"], result.times["serverResidual"] = begin, commit, wait, wall-previous-begin-commit-wait
		for name, stage := range map[string]telemetry.Stage{"begin": telemetry.SQLBegin, "commit": telemetry.CommitSQL} {
			result.statements[name] = int(stages.Index(int(stage)).FieldByName("count").Int())
		}
	}
	if w.Code != status || !writer || acquired.IsZero() || timeLock && !committed.After(acquired) || result.tx == 0 {
		t.Fatalf("%s %s n=%v HTTP %d discussion writer=%t issue header=%t tx=%d held=%s: %.160s", driver, op, size, w.Code, writer, !acquired.IsZero(), result.tx, result.held, w.Body)
	}
	if op == "status" {
		var issue domain.Issue
		n := size.recipients
		if json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.ID != id || issue.State.ID != target || issue.Version != int64(sample+2) {
			t.Fatalf("unexpected issue response for sample %d", sample)
		}
		if size.fresh {
			if result.notices != 0 || result.deliveries != 0 || result.inboxRows != 3*n {
				t.Fatalf("fresh status n=%d lock pages=%d/%d rows=%d", n, result.notices, result.deliveries, result.inboxRows)
			}
			return result
		}
		limit := 200
		if driver == "sqlite" {
			limit = 90
		}
		writes := (n+limit-1)/limit + (2*n+limit-1)/limit
		if size.statusPressure {
			writes = 3 * n
		}
		if result.notices != (n+199)/200 || result.deliveries != (2*n+199)/200 || result.inboxWrites != writes || result.inboxRows != 3*n {
			t.Fatalf("status n=%d lock pages=%d/%d writes=%d rows=%d", n, result.notices, result.deliveries, result.inboxWrites, result.inboxRows)
		}
		if application {
			result.inboxCapture = captureReads
			for i, page := range pages {
				want := statusInboxCaptureSQL(page.rows)
				for j, offset := range [...]int{-2, -1, 1, 2, 3} {
					k := page.index + offset
					if k < 0 || k >= len(statements) || statements[k] != want[j] {
						t.Fatalf("status n=%d page %d (%d rows) unexpected capture SQL at offset %d", n, i, page.rows, offset)
					}
					if j >= 3 {
						result.inboxCapture++
					}
				}
				if k := page.index + 4; k < len(statements) && (statements[k] == want[3] || statements[k] == want[4]) {
					t.Fatalf("status n=%d page %d extra capture write", n, i)
				}
			}
			if captureReads != 3*writes || result.inboxCapture != 5*writes {
				t.Fatalf("status n=%d capture reads=%d statements=%d pages=%d", n, captureReads, result.inboxCapture, writes)
			}
		}
		return result
	}
	if op == "edit" {
		if result.children != 0 || result.comments != 1 || result.subscriptions != 0 {
			t.Fatalf("%s %v plain edit child counts=%d comments=%d subscriptions=%d", driver, size, result.children, result.comments, result.subscriptions)
		}
		if result.notices+result.deliveries+result.order+result.history != 0 || result.references != 1 {
			t.Fatalf("%s %v plain edit history=%d locks=%d order=%d references=%d", driver, size, result.history, result.notices+result.deliveries, result.order, result.references)
		}
	} else {
		if op != "create" && (result.children == 0 || parents != 1+size.replies) {
			t.Fatalf("%s %s frontier counts=%d parents=%d want %d", driver, op, result.children, parents, 1+size.replies)
		}
		if !size.fresh && size.recipients > 0 && (result.notices == 0 || result.deliveries == 0) {
			t.Fatalf("%s %s recipients=%d missing discussion locks: notices=%d deliveries=%d", driver, op, size.recipients, result.notices, result.deliveries)
		}
	}
	// These fixtures fit one key list per kind. Only split lock pages
	// need a separate ordering read, deliveries before notifications.
	var wantOrder []string
	if driver == "mysql" && grouped {
		if result.deliveries > 1 {
			wantOrder = append(wantOrder, "delivery")
		}
		if result.notices > 1 {
			wantOrder = append(wantOrder, "notification")
		}
	}
	if !slices.Equal(orderKinds, wantOrder) {
		t.Fatalf("%s %s recipients=%d ordering reads=%v want %v", driver, op, size.recipients, orderKinds, wantOrder)
	}
	if op == "create" || op == "edit" || op == "structured" {
		result.response = slices.Clone(w.Body.Bytes())
		var c domain.Comment
		if json.Unmarshal(w.Body.Bytes(), &c) != nil || c.ID == "" || c.Body != fmt.Sprintf("Message %d", sample) || op != "create" && (c.ID != id+"_root" || c.Version != int64(sample+2)) {
			t.Fatalf("%s sample %d returned an unexpected comment", op, sample)
		}
	}
	var want []string
	if !size.fresh && (op == "create" || op == "resolve" || op == "structured") {
		for i := range size.recipients {
			n := fmt.Sprintf("notice_%s_%04d", id, i)
			want = append(want, "notification/"+n, "delivery/delivery_"+n+"_desktop", "delivery/delivery_"+n+"_chat")
		}
	}
	slices.Sort(want)
	if !slices.Equal(result.keys, want) {
		t.Fatalf("%s sorted lock keys=%d want %d", op, len(result.keys), len(want))
	}
	result.keys = nil
	return result
}

func TestDiscussionNoticeStatements(t *testing.T) {
	sizes := []discussionSize{{recipients: 1}, {recipients: 5}, {recipients: 101}}
	f, db := discussionFixture(t, sizes, false)
	for _, size := range sizes {
		n := size.recipients
		for _, op := range []string{"create", "edit", "resolve"} {
			s := discussionRequest(t, f, nil, db.driver, size, op, 0)
			t.Logf("%s n=%d sql=%d tx=%d notice=%d delivery=%d order=%d", op, n, s.sql, s.tx, s.notices, s.deliveries, s.order)
			if op == "edit" {
				continue // discussionRequest requires zero reads and locks.
			}
			if s.notices != (n+199)/200 || s.deliveries != (2*n+199)/200 {
				t.Errorf("%s n=%d notice locks=%d delivery locks=%d", op, n, s.notices, s.deliveries)
			}
		}
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND resource_id=? AND kind='notification' AND status='unread'", f.data.Workspace.URLKey, size.issue()).Scan(&count); err != nil || count != n {
			t.Fatalf("active notices=%d want %d: %v", count, n, err)
		}
	}
}

func TestDiscussionFreshInboxStatements(t *testing.T) {
	sizes := []discussionSize{{recipients: 5, fresh: true}, {recipients: 50, fresh: true}, {recipients: 799, fresh: true}}
	f, db := discussionFixture(t, sizes, false)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	limit := 200
	if db.driver == "sqlite" {
		limit = 90
	}
	for _, size := range sizes {
		n := size.recipients
		s := discussionRequest(t, f, rec, db.driver, size, "create", 0)
		t.Logf("%s n=%d sql=%d inserts=%d wall=%s held=%s stages=%v", db.driver, n, s.sql, s.inboxWrites, s.wall, s.held, s.times)
		if s.inboxRows != 3*n || s.inboxWrites != (n+limit-1)/limit+(2*n+limit-1)/limit || s.probes != 0 || s.notices+s.deliveries != 0 {
			t.Errorf("n=%d inbox rows=%d statements=%d probes=%d locks=%d", n, s.inboxRows, s.inboxWrites, s.probes, s.notices+s.deliveries)
		}
	}
}

func TestDiscussionCreateStatements(t *testing.T) {
	sizes := []discussionSize{{recipients: 5}, {recipients: 50}, {recipients: 799}}
	f, db := discussionFixture(t, sizes, false)
	for _, size := range sizes {
		n := size.recipients
		s := discussionRequest(t, f, nil, db.driver, size, "create", 0)
		t.Logf("%s n=%d statements=%d points=%d ranges=%d tails=%d", db.driver, n, s.sql, s.points, s.ranges, s.tails)
		limit := 200
		if db.driver == "sqlite" {
			limit = 90
		}
		if s.inboxRows != 3*n || s.inboxWrites != (n+limit-1)/limit+(2*n+limit-1)/limit {
			t.Errorf("n=%d inbox rows=%d statements=%d", n, s.inboxRows, s.inboxWrites)
		}
		if db.driver == "mysql" && (n == 5 && s.sql > 107 || n == 799 && s.sql > 220) {
			t.Errorf("n=%d observed %d statements", n, s.sql)
		}
		if s.subscriptions != 0 {
			t.Errorf("n=%d top-level comment read subscriptions %d times", n, s.subscriptions)
		}
		if s.probes != 0 {
			t.Errorf("n=%d repeated inbox reads=%d", n, s.probes)
		}
		// Activity and comment are singletons. At 50 recipients the first
		// page also holds 100 deliveries and 26 notices in separate fields.
		// At 799 one of the 18 full pages also spans both fields.
		if s.points != map[int]int{50: 2, 799: 2}[n] || s.ranges != map[int]int{50: 2, 799: 19}[n] || s.tails != 1 {
			t.Errorf("n=%d journal deletes by point/range/token = %d/%d/%d", n, s.points, s.ranges, s.tails)
		}
		if s.notices != (n+199)/200 || s.deliveries != (2*n+199)/200 {
			t.Errorf("n=%d lock pages = %d/%d", n, s.notices, s.deliveries)
		}
	}
}

func TestDiscussionPlainEditStatements(t *testing.T) {
	cases := []struct {
		size                             discussionSize
		history, references, mysqlBefore int
	}{
		{discussionSize{recipients: 5}, 6, 2, 68},
		{discussionSize{recipients: 50}, 10, 2, 72},
		{discussionSize{recipients: 799}, 85, 5, 162},
		{discussionSize{replies: 5}, 0, 1, 62},
		{discussionSize{replies: 998}, 0, 1, 101},
	}
	var sizes []discussionSize
	for _, c := range cases {
		sizes = append(sizes, c.size)
	}
	f, db := discussionFixture(t, sizes, false)
	for _, c := range cases {
		old := discussionRequest(t, f, nil, db.driver, c.size, "structured", 0)
		edit := discussionRequest(t, f, nil, db.driver, c.size, "edit", 1)
		n := c.size.recipients
		if old.history != c.history || old.references != c.references || old.notices != (n+199)/200 || old.deliveries != (2*n+199)/200 {
			t.Fatalf("%v full inputs history=%d references=%d locks=%d/%d", c.size, old.history, old.references, old.notices, old.deliveries)
		}
		// The full control counts and reads one header page per frontier.
		// SQLite can omit a header when the snapshot count is zero.
		replies := c.size.replies
		batches := 1 + (replies+199)/200
		if old.children != batches || old.comments != 1+replies || old.subscriptions != 1 {
			t.Fatalf("%v full inputs child counts=%d comments=%d subscriptions=%d", c.size, old.children, old.comments, old.subscriptions)
		}
		headers := batches
		if db.driver == "sqlite" {
			headers = 0
			if replies > 0 {
				headers = 1
			}
		}
		walk := batches + headers + (replies+31)/32
		saved := c.history + c.references - 1 + old.notices + old.deliveries + old.order + walk + old.subscriptions
		t.Logf("%s %v statements %d -> %d", db.driver, c.size, old.sql, edit.sql)
		if old.sql-edit.sql != saved || db.driver == "mysql" && (old.sql > c.mysqlBefore || edit.sql > 59) {
			t.Errorf("%s %v statements %d -> %d, want %d fewer", db.driver, c.size, old.sql, edit.sql, saved)
		}
	}
}

func TestDiscussionFrontierStatements(t *testing.T) {
	sizes := []discussionSize{{replies: 5}, {replies: 201}}
	f, db := discussionFixture(t, sizes, false)
	for _, size := range sizes {
		for _, op := range []string{"edit", "reaction", "delete"} {
			s := discussionRequest(t, f, nil, db.driver, size, op, 0)
			wantChildren := 1 + (size.replies+199)/200
			if op == "edit" {
				wantChildren = 0
			}
			if s.children != wantChildren {
				t.Errorf("%s replies=%d child counts=%d want %d", op, size.replies, s.children, wantChildren)
			}
			var count int
			want := 1 + size.replies
			if op == "delete" {
				want = 0
			}
			if err := db.QueryRow("SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?", f.data.Workspace.URLKey, size.issue()).Scan(&count); err != nil || count != want {
				t.Fatalf("comments=%d want %d: %v", count, want, err)
			}
		}
	}
}

func TestDiscussionNoticeCost(t *testing.T) {
	discussionCostSamples(t, []discussionSize{{recipients: 5}, {recipients: 50}, {recipients: 799}}, 20, "create", "edit")
}

func TestDiscussionFrontierCost(t *testing.T) {
	discussionCostSamples(t, []discussionSize{{replies: 5}, {replies: 998}}, 7, "edit")
}

func discussionCostSamples(t *testing.T, sizes []discussionSize, samples int, ops ...string) {
	if run := flag.Lookup("test.run").Value.String(); run != "^"+t.Name()+"$" && run != t.Name() {
		t.Skip("select by exact test name")
	}
	f, db := discussionFixture(t, sizes, true)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	var details []string
	for _, size := range sizes {
		line := fmt.Sprintf("%s recipients=%d replies=%d n=%d", db.driver, size.recipients, size.replies, samples)
		for _, op := range ops {
			var walls, holds []time.Duration
			var counts []int
			for i := range samples {
				s := discussionRequest(t, f, rec, db.driver, size, op, i)
				walls, holds, counts = append(walls, s.wall), append(holds, s.held), append(counts, s.sql)
				details = append(details, fmt.Sprintf("%v %s #%d wall=%s held=%s tx=%d sql=%d notices=%d deliveries=%d children=%d order=%d driverSQL+stages=%v", size, op, i, s.wall, s.held, s.tx, s.sql, s.notices, s.deliveries, s.children, s.order, s.times))
				if i == 0 {
					line += fmt.Sprintf(" %s notice/delivery/frontier=%d/%d/%d order=%d tx=%d", op, s.notices, s.deliveries, s.children, s.order, s.tx)
				}
			}
			slices.Sort(walls)
			slices.Sort(holds)
			slices.Sort(counts)
			line += fmt.Sprintf(" p50=%s held_p50=%s SQL_p50=%d", walls[(samples-1)/2], holds[(samples-1)/2], counts[(samples-1)/2])
		}
		t.Log(line)
	}
	for _, line := range details {
		t.Log(line)
	}
}

func postDiscussionComment(t *testing.T, ctx context.Context, f scalePlatformFixture, issue, body, key string) domain.Comment {
	t.Helper()
	path := "/api/issues/" + issue + "/comments"
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
	r.Header = scaleSmallReadRequest(f, path).Header
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	var comment domain.Comment
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &comment) != nil || comment.ID == "" {
		t.Fatalf("comment create returned HTTP %d: %.160s", w.Code, w.Body)
	}
	return comment
}

func TestDiscussionCreateRetriesUnreadSelection(t *testing.T) {
	var sizes []discussionSize
	for _, name := range []string{"read", "unread", "firstDelivery", "lastDelivery"} {
		sizes = append(sizes, discussionSize{recipients: 5, suffix: name})
	}
	f, db := discussionFixture(t, sizes, false)
	ws := f.data.Workspace.URLKey
	peer := f.repository
	if db.driver != "sqlite" {
		peer = openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	}
	for _, size := range sizes {
		t.Run(size.suffix, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			issue := size.issue()
			id := "notice_" + issue + "_0000"
			var owner string
			if err := db.QueryRow("SELECT owner_id FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?", ws, id).Scan(&owner); err != nil {
				t.Fatal(err)
			}
			setRead := func(read bool) {
				n, err := peer.UpdateNotificationRecord(ctx, ws, owner, id, "notification.updated", nil, func(n *domain.Notification) {
					n.UpdatedAt = time.Now().UTC()
					n.ReadAt = nil
					if read {
						n.ReadAt = &n.UpdatedAt
					}
				})
				if err != nil || (n.ReadAt != nil) != read {
					t.Fatalf("peer read=%t: %v", read, err)
				}
			}
			if size.suffix == "unread" {
				setRead(true)
			}
			counts, changed := 0, false
			observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				unread := strings.Contains(q, "kind='notification'") && strings.Contains(q, "status='unread'")
				if unread && strings.HasSuffix(q, ") discussion_selection") {
					counts++
				}
				if changed || counts != 1 || db.driver == "sqlite" {
					return
				}
				switch size.suffix {
				case "read", "unread":
					if unread && strings.HasPrefix(q, "SELECT CASE WHEN ") {
						changed = true
						setRead(size.suffix == "read")
					}
				default:
					if strings.HasPrefix(q, "SELECT 0 AS ordinal,") && len(args) == 50 && args[2] == "delivery" {
						changed = true
						at := 4
						if size.suffix == "lastDelivery" {
							at = len(args) - 1
						}
						result, err := db.Exec("DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND id=?", ws, args[at])
						if err != nil {
							t.Fatal(err)
						}
						if n, err := result.RowsAffected(); err != nil || n != 1 {
							t.Fatalf("removed %d deliveries: %v", n, err)
						}
						repairFixtureJournal(t, peer) // The raw delete bypasses the writer's journal.
					}
				}
			})
			const body = `{"body":"New comment"}`
			first := postDiscussionComment(t, observed, f, issue, body, issue)
			replayed := postDiscussionComment(t, ctx, f, issue, body, issue)
			want := 2
			if db.driver == "sqlite" {
				want = 1 // The SQLite transaction already holds the writer lock.
			}
			if counts != want || changed != (want == 2) || first.ID != replayed.ID {
				t.Fatalf("counts=%d peer=%t replay=%t", counts, changed, first.ID == replayed.ID)
			}
			var comments int
			if err := db.QueryRow("SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?", ws, issue).Scan(&comments); err != nil || comments != 2 {
				t.Fatalf("comments including root=%d: %v", comments, err)
			}
			if changed && size.suffix == "read" {
				n, err := peer.NotificationRecord(ctx, ws, owner, id)
				if err != nil || n.ReadAt == nil || n.OccurrenceCount != 1 {
					t.Fatalf("read notice changed: count=%d err=%v", n.OccurrenceCount, err)
				}
			}
		})
	}
}

func TestDiscussionReplyReadsFirstMute(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true") // Return the invitation token.
	size := discussionSize{recipients: 5}
	f, db := discussionFixture(t, []discussionSize{size}, false)
	ws, issue := f.data.Workspace.URLKey, size.issue()
	member, user := resourceAccessScaleJoin(t, f, "New subscriber", ws+"-subscriber@example.test", "member", f.data.Teams[0].ID)
	channel := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": true}}
	authRequest[domain.NotificationPreferences](t, member, http.MethodPatch, f.host.URL+"/api/notification-preferences", domain.NotificationPreferences{Inbox: channel, Email: channel, EmailFormat: "immediate"}, ws, http.StatusOK)
	peer := f.host
	if db.driver != "sqlite" {
		service := newDiscussionServer(t, platformDatabaseFixtureScaleDatabaseConfig(t))
		peer = httptest.NewServer(newTestHandler(t, service))
		t.Cleanup(peer.Close)
		if err := service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var raw []byte
	if err := db.QueryRow("SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	var manifest map[string]string
	if json.Unmarshal(raw, &root) != nil || json.Unmarshal(root["_flowCollections"], &manifest) != nil {
		t.Fatal("missing workspace manifest")
	}
	delete(root, "threadSubscriptions")
	delete(manifest, "threadSubscriptions")
	root["_flowCollections"] = mustJSON(t, manifest)
	if _, err := db.Exec("UPDATE workspace_states SET data=? WHERE workspace_key=?", mustJSON(t, root), ws); err != nil {
		t.Fatal(err)
	}
	repairFixtureJournal(t, f.repository) // The raw update bypasses the writer's journal.

	thread := issue + "_root"
	muteThenFollow := func() {
		path := peer.URL + "/api/issues/" + issue
		mute := authRequest[domain.ThreadSubscription](t, member, http.MethodPut, path+"/comments/"+thread+"/subscription", domain.ThreadSubscriptionInput{State: "muted"}, ws, http.StatusOK)
		followed := authRequest[domain.Issue](t, member, http.MethodPatch, path, map[string][]string{"addedSubscriberIds": {user.ID}}, ws, http.StatusOK)
		if mute.State != "muted" || mute.UserID != user.ID || mute.CommentID != thread || len(followed.SubscriberIDs) != 6 || !slices.Contains(followed.SubscriberIDs, user.ID) {
			t.Fatal("expected a muted sixth subscriber")
		}
	}
	if db.driver == "sqlite" {
		// SQLite serializes writers before the manifest read.
		muteThenFollow()
	}
	reads, locks, manifests := 0, 0, 0
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		switch {
		case strings.Contains(q, "_flowCollections") && strings.HasSuffix(q, " FROM workspace_states WHERE workspace_key=?"):
			manifests++
		case manifests != 0 && strings.Contains(q, "ELSE NULL END,collection_order,") && strings.Contains(q, " FROM issue_records ") && (db.driver == "sqlite" || strings.HasSuffix(q, " FOR UPDATE")):
			locks++
			if locks == 1 && db.driver != "sqlite" {
				muteThenFollow()
			}
		case strings.HasPrefix(q, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions'"):
			reads++
			if locks != 1 || len(args) != 2 || args[1] != thread {
				t.Error("expected the root subscription lookup under the issue lock")
			}
		}
	})
	reply := postDiscussionComment(t, observed, f, issue, fmt.Sprintf(`{"body":"Reply","parentId":%q}`, thread), "reply")
	if reply.ParentID == nil || *reply.ParentID != thread || manifests != 1 || locks != 1 || reads != 1 {
		t.Fatalf("manifests=%d locks=%d thread reads=%d", manifests, locks, reads)
	}
	check := func(want int) {
		t.Helper()
		var notices, emails int
		if err := db.QueryRow("SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? AND owner_id=?", ws, issue, user.ID).Scan(&notices); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_content_records d JOIN workspace_content_records n
			ON n.workspace_key=d.workspace_key AND n.id=d.parent_id AND n.kind='notification'
			WHERE d.workspace_key=? AND d.kind='delivery' AND d.owner_id=? AND n.resource_id=? AND d.id LIKE '%_email'`, ws, user.ID, issue).Scan(&emails); err != nil {
			t.Fatal(err)
		}
		if notices != want || emails != want {
			t.Fatalf("sixth subscriber notices=%d emails=%d want %d each", notices, emails, want)
		}
	}
	check(0)
	postDiscussionComment(t, ctx, f, issue, `{"body":"A new thread"}`, "top")
	check(1)
}

func statusInboxSizes() []discussionSize {
	return []discussionSize{{recipients: 5, status: true}, {recipients: 50, status: true}, {recipients: 799, status: true}}
}

func TestIssueStatusInboxBudget(t *testing.T) {
	size := discussionSize{recipients: 50, status: true, statusPressure: true}
	f, db := discussionFixture(t, []discussionSize{size}, false)
	s := discussionRequest(t, f, nil, db.driver, size, "status", 0)
	if s.versionLocks != 2 || s.probes != 6*size.recipients {
		t.Fatalf("%s version locks=%d point reads=%d", db.driver, s.versionLocks, s.probes)
	}
}

func TestIssueStatusInboxStatements(t *testing.T) {
	sizes := statusInboxSizes()
	f, db := discussionFixture(t, sizes, false)
	for _, size := range sizes {
		s := discussionRequest(t, f, nil, db.driver, size, "status", 0)
		common := s.sql - s.inboxCapture
		t.Logf("%s %s n=%d sql=%d inbox capture=%d common=%d locks=%d/%d probes=%d", db.driver, f.repository.RecordJournalCapture(), size.recipients, s.sql, s.inboxCapture, common, s.notices, s.deliveries, s.probes)
		// Without triggers the server also sends the journal rows of the issue,
		// its activity and its event. Only the inbox part is counted apart.
		small := 88
		if f.repository.RecordJournalCapture() == store.RecordJournalCaptureApplication {
			small = 89
		}
		if size.recipients == 5 && common > small || size.recipients == 799 && common > 160 {
			t.Errorf("%s status n=%d observed %d common statements", db.driver, size.recipients, common)
		}
		if s.probes != 0 || s.versionLocks != s.notices+s.deliveries {
			t.Errorf("status n=%d repeated reads=%d version lock pages=%d", size.recipients, s.probes, s.versionLocks)
		}
	}
}

// Run this same test on each revision. Verify the observed writer for
// every sample, including the full pair of point reads on the control.
func TestIssueStatusInboxCost(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != "^"+t.Name()+"$" && run != t.Name() {
		t.Skip("select by exact test name")
	}
	sizes := statusInboxSizes()
	f, db := discussionFixture(t, sizes, true)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	const samples = 7
	arm := ""
	for _, size := range sizes {
		var walls, holds []time.Duration
		var calls []int
		for i := range samples {
			s := discussionRequest(t, f, rec, db.driver, size, "status", i)
			path := "locked"
			switch {
			case s.versionLocks == 0 && s.probes == 6*size.recipients:
				path = "point"
			case s.versionLocks != s.notices+s.deliveries || s.probes != 0:
				t.Fatalf("incomplete status sample n=%d probes=%d version locks=%d", size.recipients, s.probes, s.versionLocks)
			}
			if arm != "" && path != arm {
				t.Fatal("mixed status writers")
			}
			arm = path
			walls, holds, calls = append(walls, s.wall), append(holds, s.held), append(calls, s.sql)
			t.Logf("%s %s n=%d #%d wall=%s held=%s sql=%d inbox capture=%d probes=%d writes=%d stages=%v", db.driver, arm, size.recipients, i, s.wall, s.held, s.sql, s.inboxCapture, s.probes, s.inboxWrites, s.times)
		}
		slices.Sort(walls)
		slices.Sort(holds)
		slices.Sort(calls)
		t.Logf("%s %s n=%d requests=%d wall_p50=%s held_p50=%s sql_p50=%d", db.driver, arm, size.recipients, samples, walls[samples/2], holds[samples/2], calls[samples/2])
	}
}
