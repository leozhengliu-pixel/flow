package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// projectLinkWriteCost is what one portfolio document write cost.
type projectLinkWriteCost struct {
	statements, written int
	read                int64
	elapsed             time.Duration
}

// projectLinkWrite runs one portfolio document write and measures its SQL
// statements, the bytes they sent and the spool bytes it read.
func projectLinkWrite(t *testing.T, write func(context.Context) error) projectLinkWriteCost {
	t.Helper()
	var closes []func()
	ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool {
		closes = append(closes, close)
		return true
	})
	var cost projectLinkWriteCost
	ctx = WithSQLStatementObserver(ctx, func(string) { cost.statements++ })
	ctx = withSQLWriteBytesObserver(ctx, func(bytes int) { cost.written += bytes })
	before := metadataLogicalSpoolReadBytes.Load()
	began := time.Now()
	err := write(ctx)
	cost.elapsed = time.Since(began)
	cost.read = metadataLogicalSpoolReadBytes.Load() - before
	for _, close := range closes {
		close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return cost
}

func TestPortfolioDocumentCreateLocksAuthorizationAfterCallback(t *testing.T) {
	checkPortfolioDocumentCreateRaces(t, 1)
}

// An unrelated revision does not require a retry. Repeated changes of
// the authorization revision each require a fresh attempt.
func TestPortfolioDocumentCreateRetriesRepeatedRevisionRaces(t *testing.T) {
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver == "" || driver == "sqlite" {
		t.Skip("requires concurrent writes during the callback")
	}
	checkPortfolioDocumentCreateRaces(t, fullMutationAttempts)
}

func checkPortfolioDocumentCreateRaces(t *testing.T, changes int) {
	t.Helper()
	f := journalScaleDatabase(t)
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	workspace := f.data.Workspace.URLKey
	var epochReads, callbacks, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.created" {
			events++
		}
	})
	projectLinkWrite(t, func(ctx context.Context) error {
		ctx = WithSQLStatementObserver(ctx, func(statement string) {
			if !strings.HasPrefix(statement, "SELECT epoch FROM workspace_authz_epochs ") {
				return
			}
			epochReads++
			if view.dialect != "sqlite" {
				wantLock := epochReads%2 == 0
				if strings.HasSuffix(statement, " FOR UPDATE") != wantLock || strings.HasSuffix(statement, " FOR SHARE") {
					t.Errorf("authorization read %d took the wrong lock: %s", epochReads, statement)
				}
			}
		})
		return view.CreatePortfolioDocument(ctx, workspace, PortfolioDocumentCreate{}, nil, func(data *domain.Bootstrap) (string, error) {
			callbacks++
			if epochReads != 2*callbacks-1 {
				t.Errorf("callback %d saw %d authorization reads", callbacks, epochReads)
			}
			if callbacks <= changes && view.dialect != "sqlite" {
				// A concurrent policy change can finish while the callback runs.
				// The first attempt must then be discarded before writing.
				change, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				if _, err := f.db.ExecContext(change, `UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?`, f.data.Workspace.ID); err != nil {
					return "", err
				}
			}
			doc := domain.Document{ID: "epoch-fenced", SlugID: "epoch-fenced", Title: "Epoch fenced", Creator: data.Viewer, Version: 1}
			data.Documents = append([]domain.Document{doc}, data.Documents...)
			return doc.ID, nil
		})
	})
	wantCallbacks := 1
	if view.dialect != "sqlite" {
		wantCallbacks += changes
	}
	if callbacks != wantCallbacks || epochReads != 2*wantCallbacks || events != 1 {
		t.Fatalf("create ran %d callbacks and %d epoch reads, published %d events", callbacks, epochReads, events)
	}
}

func TestPortfolioDocumentCreateSkipsUnrelatedSnapshotFrames(t *testing.T) {
	metadataLogicalSpoolCounting.Store(true)
	t.Cleanup(func() { metadataLogicalSpoolCounting.Store(false) })
	measure := func(records int) projectLinkWriteCost {
		f := journalScaleDatabase(t)
		workspace := f.data.Workspace.URLKey
		at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.hot_document_seed", "", nil, func(data *domain.Bootstrap) error {
			data.Documents = append(data.Documents, domain.Document{ID: "first-document", SlugID: "first-document", Title: "First", CreatedAt: at})
			for i := range records {
				id := fmt.Sprintf("unrelated-%04d", i)
				data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, Lead: &data.Viewer,
					Description: strings.Repeat("Project description. ", 300), CreatedAt: at})
				data.Trash = append(data.Trash, domain.TrashEntry{ID: id, ResourceType: "project", ResourceID: id,
					Payload: json.RawMessage(`{"title":"` + id + `"}`), DeletedBy: data.Viewer, DeletedAt: at})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view := documentPointView(t, f)
		view.metadataResidency.requireCoverage = true
		cost := projectLinkWrite(t, projectLinkCreate(view, workspace, "standalone-document", nil, at))
		if view.WorkspaceMetadataDecodes() != 0 || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("document creation filled a workspace snapshot or retained work")
		}
		t.Logf("%d unrelated projects and trash entries: scanned %d spool bytes, sent %d SQL bytes in %d statements (%s)",
			records, cost.read, cost.written, cost.statements, cost.elapsed)
		return cost
	}
	small, large := measure(8), measure(256)
	if large.statements != small.statements || large.written > small.written+256 || large.read > small.read+8192 {
		t.Fatalf("unrelated metadata increased document creation work: small %+v, large %+v", small, large)
	}
}

func TestDocumentDeleteScopedReleaseFailure(t *testing.T) {
	_, view, workspace := scaleColdWriteFixture(t)
	const id = "coordinated-delete"
	at := time.Now().UTC()
	projectLinkWrite(t, projectLinkCreate(view, workspace, id, nil, at))
	var releases, events int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
		if err := run(); err != nil {
			return err
		}
		releases++
		return fmt.Errorf("release failed")
	}))
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.deleted" && event.AggregateID == id {
			events++
		}
	})
	projectLinkWrite(t, projectLinkDelete(view, workspace, id, at.Add(time.Minute)))
	if releases != 1 || events != 1 {
		t.Fatalf("releases=%d events=%d", releases, events)
	}
}

func TestPortfolioDocumentPublishesBeforeEventNumbering(t *testing.T) {
	f := journalScaleDatabase(t)
	view := documentPointView(t, f)
	view.metadataResidency.requireCoverage = true
	workspace := f.data.Workspace.URLKey
	var observed int
	f.db.commitHooks.Store(&commitHooks{afterSequence: func(tx *sqlTx) {
		if tx.metadataCommitStamps[workspace] == nil {
			return
		}
		observed++
		stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
		if err != nil || !view.residentPeerSourceCurrent(workspace, stamp) {
			t.Errorf("event numbering completed before its committed document generation was visible: %v", err)
		}
	}})
	t.Cleanup(func() { f.db.commitHooks.Store(nil) })
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	projectLinkWrite(t, projectLinkCreate(view, workspace, "sequenced-document", nil, at))
	projectLinkWrite(t, projectLinkDelete(view, workspace, "sequenced-document", at.Add(time.Minute)))
	if observed != 2 {
		t.Fatalf("observed %d document commits, want 2", observed)
	}
}

func TestPortfolioDocumentCreateIgnoresUnrelatedRevisionRace(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires read-committed MySQL transactions")
	}
	f, view, workspace := coldIncrementalFixture(t)
	const documentID = "revision-fenced"
	var attempts, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.created" {
			events++
		}
	})
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[workspace] == nil {
			return
		}
		attempts++
		if attempts == 1 {
			// Advance the revision as an unrelated commit would, after
			// this transaction has already staged the document and its event.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,0,1)
				ON CONFLICT(workspace_key,kind,shard) DO UPDATE SET revision=workspace_cache_revisions.revision+1`, workspace, cacheKindMetadata); err != nil {
				t.Fatal(err)
			}
		}
	}})
	t.Cleanup(func() { f.db.commitHooks.Store(nil) })
	projectLinkWrite(t, projectLinkCreate(view, workspace, documentID, nil, time.Now().UTC()))
	var persisted int
	err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.created' AND aggregate_id=?`,
		f.data.Workspace.ID, documentID).Scan(&persisted)
	if err != nil || attempts != 1 || events != 1 || persisted != 1 {
		t.Fatalf("attempts=%d realtime events=%d persisted events=%d err=%v", attempts, events, persisted, err)
	}
}

func TestPortfolioDocumentTrashKeepsSQLiteWriteSnapshot(t *testing.T) {
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "" && driver != "sqlite" {
		t.Skip("requires a SQLite write snapshot")
	}
	f := journalScaleDatabase(t)
	scaleHotDocumentSeed(t, f, 90)
	workspace := f.data.Workspace.URLKey
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	const documentID = "trash-with-concurrent-activity"
	const projectID = "hot-project-0004"
	at := time.Now().UTC()
	projectLinkWrite(t, projectLinkCreate(view, workspace, documentID, []string{projectID}, at))
	conn, err := f.db.DB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), `PRAGMA busy_timeout=0`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(t.Context(), `PRAGMA busy_timeout=5000`)
	var attempts, events int
	var touchErr error
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.deleted" {
			events++
		}
	})
	projectLinkWrite(t, func(ctx context.Context) error {
		ctx = WithSQLStatementObserver(ctx, func(statement string) {
			if !strings.HasPrefix(statement, "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
				return
			}
			attempts++
			if attempts != 1 {
				return
			}
			// Try to commit activity after trash reads its snapshot.
			// Activity alone leaves the workspace metadata revision unchanged.
			_, touchErr = conn.ExecContext(t.Context(), `UPDATE workspace_memberships SET last_seen_at=? WHERE workspace_id=? AND user_id=?`,
				formatStoredTime(at.Add(time.Minute)), f.data.Workspace.ID, f.data.Viewer.ID)
		})
		return projectLinkDelete(view, workspace, documentID, at.Add(time.Minute))(ctx)
	})
	if attempts != 1 || !sqliteBusy(touchErr) || events != 1 {
		t.Fatalf("linked trash ran %d attempts and published %d events, concurrent activity error: %v", attempts, events, touchErr)
	}
	var persisted int
	err = f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.deleted' AND aggregate_id=?`,
		f.data.Workspace.ID, documentID).Scan(&persisted)
	if err != nil || persisted != 1 {
		t.Fatalf("linked trash persisted %d events: %v", persisted, err)
	}
}

// projectLinkCreate creates document id linked to projects as the document
// create callback does: the document first, a document resource on each
// linked project.
func projectLinkCreate(repo *SQLiteStore, workspace, id string, projects []string, at time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		payload := map[string]any{"title": "Document " + id, "projectIds": projects}
		return repo.CreatePortfolioDocument(ctx, workspace, PortfolioDocumentCreate{ProjectIDs: projects}, payload, func(data *domain.Bootstrap) (string, error) {
			document := domain.Document{ID: id, SlugID: id, Title: "Document " + id, ProjectIDs: slices.Clone(projects), TeamIDs: []string{},
				SubscriberIDs: []string{data.Viewer.ID}, Creator: data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
			data.Documents = append([]domain.Document{document}, data.Documents...)
			linked := 0
			for i := range data.Projects {
				if slices.Contains(projects, data.Projects[i].ID) {
					linked++
					data.Projects[i].Resources = append(data.Projects[i].Resources, domain.ProjectResource{ID: id, ProjectID: data.Projects[i].ID, Type: "document",
						Title: document.Title, URL: "/" + data.Workspace.URLKey + "/document/" + id, PinnedTeamIDs: []string{}, CreatedAt: at})
				}
			}
			if linked != len(projects) {
				return "", fmt.Errorf("the create was given %d of %d projects", linked, len(projects))
			}
			data.AuditLog = append(data.AuditLog, domain.AuditLogEntry{ID: "audit-" + id + "-" + data.Workspace.ID, ResourceID: id, Action: "created", ResourceType: "document", Actor: data.Viewer, CreatedAt: at})
			return id, nil
		})
	}
}

// projectLinkDelete moves document id to the trash and detaches it from its
// projects, as the document delete callback does.
func projectLinkDelete(repo *SQLiteStore, workspace, id string, at time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		return repo.DeletePortfolioDocument(ctx, workspace, id, nil, func(data *domain.Bootstrap, resolved string) error {
			index := slices.IndexFunc(data.Documents, func(document domain.Document) bool { return document.ID == resolved })
			if index < 0 {
				return fmt.Errorf("document %s not supplied", resolved)
			}
			payload, err := json.Marshal(data.Documents[index])
			if err != nil {
				return err
			}
			data.Trash = append([]domain.TrashEntry{{ID: "trash-" + resolved, ResourceType: "document", ResourceID: resolved, Title: data.Documents[index].Title,
				Payload: payload, DeletedBy: data.Viewer, DeletedAt: at, ExpiresAt: at.Add(30 * 24 * time.Hour)}}, data.Trash...)
			data.Documents = slices.Delete(data.Documents, index, index+1)
			for i := range data.Projects {
				data.Projects[i].Resources = slices.DeleteFunc(data.Projects[i].Resources, func(resource domain.ProjectResource) bool { return resource.ID == resolved })
			}
			return nil
		})
	}
}

// TestScaleProjectLinkedDocumentCreateBudget measures a document create linked
// to one project, and its delete, as the workspace gains unrelated projects.
// Both issue the same statements and write the same bytes at every workspace
// size, and linking reads no project record beyond the linked one, only the
// frame headers of the collection: the linked project's row is a point
// write. Before, the metadata plan read the identity of every project row on
// both sides and then rewrote and compared the whole projects collection for
// a progress rebuild that rebuilt nothing (10-28 s with about 4,600
// projects on MySQL).
func TestScaleProjectLinkedDocumentCreateBudget(t *testing.T) {
	metadataLogicalSpoolCounting.Store(true)
	t.Cleanup(func() { metadataLogicalSpoolCounting.Store(false) })
	type costs struct {
		unlinked, linked, deleted projectLinkWriteCost
		projectBytes              int64
	}
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	measure := func(projects int) costs {
		f := journalScaleDatabase(t)
		scaleHotDocumentSeed(t, f, projects)
		workspace := f.data.Workspace.URLKey
		view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer view.releaseMetadataLogicalSources()
		// Warm the record and statement caches of both create shapes.
		projectLinkWrite(t, projectLinkCreate(view, workspace, "warm-unlinked", nil, at))
		projectLinkWrite(t, projectLinkCreate(view, workspace, "warm-linked", []string{"hot-project-0002"}, at))
		var result costs
		result.unlinked = projectLinkWrite(t, projectLinkCreate(view, workspace, "budget-unlinked", nil, at))
		result.linked = projectLinkWrite(t, projectLinkCreate(view, workspace, "budget-linked", []string{"hot-project-0003"}, at))
		result.deleted = projectLinkWrite(t, projectLinkDelete(view, workspace, "budget-linked", at))
		if view.WorkspaceMetadataDecodes() != 0 || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("a portfolio document write decoded the workspace or leaked work")
		}
		read, found, err := view.BeginInstalledMetadataRead(t.Context(), workspace)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		defer read.Close()
		index, _, _ := metadataLogicalField("projects")
		result.projectBytes = read.source.fields[index].size
		return result
	}
	small, large := measure(40), measure(640)
	growth := large.projectBytes - small.projectBytes
	for _, c := range []struct {
		name         string
		small, large projectLinkWriteCost
	}{{"unlinked create", small.unlinked, large.unlinked}, {"linked create", small.linked, large.linked}, {"linked delete", small.deleted, large.deleted}} {
		t.Logf("%s, projects %d -> %d bytes: SQL %d -> %d, written %d -> %d bytes, spool read %d -> %d bytes, time %s -> %s",
			c.name, small.projectBytes, large.projectBytes, c.small.statements, c.large.statements, c.small.written, c.large.written, c.small.read, c.large.read, c.small.elapsed, c.large.elapsed)
		if c.large.statements != c.small.statements {
			t.Errorf("%s issued %d SQL statements with unrelated projects, %d without", c.name, c.large.statements, c.small.statements)
		}
		// Only the event and journal sequence numbers can grow by a digit.
		if c.large.written > c.small.written+256 {
			t.Errorf("%s wrote %d bytes with unrelated projects, %d without", c.name, c.large.written, c.small.written)
		}
	}
	// The link's own cost: what a linked create reads beyond an unlinked
	// one. It reads the frame headers of the projects collection (under 10%
	// of its bytes); the complete plan read about twice its bytes.
	link := func(c costs) int64 { return c.linked.read - c.unlinked.read }
	t.Logf("additional link reads: %d bytes, budget %d", link(large)-link(small), growth/8)
	if link(large)-link(small) > growth/8 {
		t.Errorf("linking a document read %d more spool bytes for %d more bytes of unrelated projects (%d -> %d)", link(large)-link(small), growth, link(small), link(large))
	}
	// A delete also finds the projects that still hold the document as a
	// resource, which reads each project's resources. The complete plan read
	// over twice the project bytes beyond an unlinked create.
	if unlink := (large.deleted.read - small.deleted.read) - (large.unlinked.read - small.unlinked.read); unlink > growth {
		t.Errorf("deleting a linked document read %d more spool bytes than an unlinked create for %d more bytes of unrelated projects", unlink, growth)
	}
}

// TestProjectLinkedDocumentPointWriteDifferential runs the same linked
// document creates, a linked delete and a linked document edit with the
// project rows planned as point rows, with the complete header plan, and with
// point plans the fast path refuses (the write runs again completely). The
// installed images, stored rows, domain events and realtime events agree.
func TestProjectLinkedDocumentPointWriteDifferential(t *testing.T) {
	t.Cleanup(func() {
		legacyMetadataPointPlansOff.Store(false)
		legacyMetadataPointRefusedForTesting.Store(false)
	})
	clock := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	var outcomes [][]any
	// "refused": the fast path refuses each point plan, and the write runs
	// again with the complete plan.
	modes := []string{"complete", "point", "refused"}
	for _, mode := range modes {
		legacyMetadataPointPlansOff.Store(mode == "complete")
		legacyMetadataPointRefusedForTesting.Store(mode == "refused")
		f := journalScaleDatabase(t)
		scaleHotDocumentSeed(t, f, 90)
		workspace := f.data.Workspace.URLKey
		repo, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer repo.releaseMetadataLogicalSources()
		var realtime []any
		repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
			raw, _ := json.Marshal(event)
			var value map[string]any
			_ = json.Unmarshal(raw, &value)
			for _, volatile := range []string{"id", "seq", "createdAt"} {
				delete(value, volatile)
			}
			realtime = append(realtime, value)
		})
		var outcome []any
		steps := []func(context.Context) error{
			projectLinkCreate(repo, workspace, "point-one", []string{"hot-project-0004"}, clock),
			projectLinkCreate(repo, workspace, "point-two", []string{"hot-project-0004", "hot-project-0050", "hot-project-0007"}, clock.Add(time.Minute)),
			projectLinkCreate(repo, workspace, "point-none", nil, clock.Add(2*time.Minute)),
			projectLinkDelete(repo, workspace, "point-one", clock.Add(3*time.Minute)),
			func(ctx context.Context) error {
				// A linked edit renames the document's project resources.
				ctx = WithMutationScope(ctx, MutationScope{Resources: []string{"point-two"}})
				ctx = WithDocumentUpdateWrite(ctx, DocumentUpdateWriteRequest{Ref: "point-two"})
				return repo.MutateWorkspace(ctx, workspace, "document.updated", "point-two", map[string]any{"title": "Renamed"}, func(data *domain.Bootstrap) error {
					index := slices.IndexFunc(data.Documents, func(document domain.Document) bool { return document.ID == "point-two" })
					if index < 0 {
						return fmt.Errorf("document not supplied")
					}
					data.Documents[index].Title, data.Documents[index].UpdatedAt = "Renamed", clock.Add(4*time.Minute)
					data.Documents[index].Version++
					renamed := 0
					for i := range data.Projects {
						if j := slices.IndexFunc(data.Projects[i].Resources, func(resource domain.ProjectResource) bool {
							return resource.ID == "point-two"
						}); j >= 0 {
							data.Projects[i].Resources = slices.Clone(data.Projects[i].Resources)
							data.Projects[i].Resources[j].Title = "Renamed"
							renamed++
						}
					}
					if renamed != 3 {
						return fmt.Errorf("the edit was given %d of 3 linked project resources", renamed)
					}
					return nil
				})
			},
		}
		for index, step := range steps {
			beforePlans := legacyMetadataPointPlans.Load()
			projectLinkWrite(t, step)
			// Linked creates and deletion use the legacy point planner. The
			// edit exercises its own scoped document profile above.
			wantPlans := int64(0)
			if mode != "complete" && (index == 0 || index == 1 || index == 3) {
				wantPlans = 1
			}
			if planned := legacyMetadataPointPlans.Load() - beforePlans; planned != wantPlans {
				t.Fatalf("%s mode step %d planned %d point fields, want %d", mode, index, planned, wantPlans)
			}
			if repo.WorkspaceMetadataDecodes() != 0 {
				t.Fatal("a portfolio document write hydrated the workspace", mode, index)
			}
			installed := scaleHotDocumentInstalled(t, repo, workspace)
			trash, err := projectLinkInstalledField(t, repo, workspace, "trash")
			if err != nil {
				t.Fatal(err)
			}
			installed["trash"] = trash
			outcome = append(outcome, installed)
		}
		outcome = append(outcome, scaleHotDocumentRows(t, f), projectLinkEvents(t, f), realtime, projectLinkJournal(t, f))
		if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		outcome = append(outcome, scaleHotDocumentInstalled(t, repo, workspace))
		if repo.metadataResidency.work.used != 0 {
			t.Fatal("a portfolio document write leaked work", mode)
		}
		raw, err := json.Marshal(outcome)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for name, value := range map[string]string{"<owner>": f.data.Viewer.ID, "<workspace-id>": f.data.Workspace.ID, "<workspace>": workspace, "<email>": f.data.Viewer.Email} {
			if value != "" {
				text = strings.ReplaceAll(text, value, name)
			}
		}
		var normalized []any
		if err := json.Unmarshal([]byte(text), &normalized); err != nil {
			t.Fatal(err)
		}
		outcomes = append(outcomes, normalized)
	}
	for index := 1; index < len(outcomes); index++ {
		for step := range outcomes[0] {
			if !reflect.DeepEqual(outcomes[0][step], outcomes[index][step]) {
				t.Fatalf("step %d differs between the complete and the %s plan: %s", step, modes[index], scaleHotDocumentDiff(outcomes[0][step], outcomes[index][step], ""))
			}
		}
	}
}

func projectLinkInstalledField(t *testing.T, repo *SQLiteStore, workspace, name string) (any, error) {
	t.Helper()
	read, found, err := repo.BeginInstalledMetadataRead(t.Context(), workspace)
	if err != nil || !found {
		return nil, fmt.Errorf("installed image missing: %v", err)
	}
	defer read.Close()
	var output strings.Builder
	if err := read.StreamFieldJSON(t.Context(), name, &output); err != nil {
		return nil, err
	}
	var value any
	err = json.Unmarshal([]byte(output.String()), &value)
	return value, err
}

// projectLinkEvents lists the portfolio document events with their payloads.
func projectLinkEvents(t *testing.T, f scaleFixture) []string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `SELECT event_type,aggregate_id,payload FROM domain_events WHERE workspace_id=? AND event_type IN ('document.created','document.deleted','document.updated') ORDER BY created_at,id`, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var kind, aggregate string
		var raw []byte
		if err := rows.Scan(&kind, &aggregate, &raw); err != nil {
			t.Fatal(err)
		}
		value, _ := json.Marshal([]any{kind, aggregate, json.RawMessage(raw)})
		result = append(result, string(value))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

// projectLinkJournal lists the record versions of the portfolio collections
// and counts the workspace's journal entries: the records each write
// journaled.
func projectLinkJournal(t *testing.T, f scaleFixture) []string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? AND field IN ('documents','projects','trash','favorites','subscriptions','drafts') ORDER BY field,record_key`, f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var field, key string
		var version, deleted int64
		if err := rows.Scan(&field, &key, &version, &deleted); err != nil {
			t.Fatal(err)
		}
		result = append(result, fmt.Sprintf("%s/%s v%d deleted=%d", field, key, version, deleted))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var entries int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM record_journal WHERE workspace_id=?`, f.data.Workspace.ID).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	return append(result, fmt.Sprintf("journal entries %d", entries))
}
