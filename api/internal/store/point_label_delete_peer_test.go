package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A request may have passed workspace authorization before it reaches the
// deletion queue. A suspension while it waits must prevent all side effects.
func TestPointLabelDeleteSuspendedMember(t *testing.T) {
	f, labels := labelBurstFixture(t, 1)
	ctx, workspace, id := t.Context(), f.data.Workspace.URLKey, labels[0].ID
	view := prepareLabelBurstView(t, f)
	request := ContextWithActor(ctx, f.data.Viewer)
	change := func(ctx context.Context, status string) error {
		_, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status=? WHERE workspace_id=? AND user_id=?", status, f.data.Workspace.ID, f.data.Viewer.ID)
		return err
	}
	if err := change(ctx, "suspended"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := change(context.Background(), "active"); err != nil {
			t.Error(err)
		}
	})
	var calls, events, hooks int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	view.SetWebhookSink(func(_ string, _ domain.DomainEvent) { hooks++ })
	err := view.MutateLabelDeletion(request, workspace, "label.deleted", id, false, func(data *domain.Bootstrap) error {
		calls++
		return removeTestLabel(id)(data)
	})
	var rows, tombstones, jobs int
	if scanErr := f.db.QueryRowContext(ctx, `SELECT
  (SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?),
  (SELECT COUNT(*) FROM issue_label_tombstones WHERE workspace_key=? AND label_id=?),
  (SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?)`,
		workspace, id, workspace, id, workspace, PostCommitCascadeIssueLabels).Scan(&rows, &tombstones, &jobs); scanErr != nil {
		t.Fatal(scanErr)
	}
	if !errors.Is(err, ErrAuthForbidden) || calls != 0 || events != 0 || hooks != 0 || rows != 1 || tombstones != 0 || jobs != 0 {
		t.Fatalf("suspended actor err=%v calls=%d events=%d hooks=%d rows=%d tombstones=%d jobs=%d", err, calls, events, hooks, rows, tombstones, jobs)
	}
}

// A group with a few references needs one scan per source. Even when
// two children match the same project, visit and rewrite it just once.
func TestPointLabelDeleteGroupReadBound(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const group = "group-to-delete"
	const other = "surviving-label"
	const count = 16
	ids := map[string]bool{}
	if err := f.MutateWorkspace(WithColdWork(ctx, "group delete fixture"), workspace, "test.seed_group", group, nil, func(data *domain.Bootstrap) error {
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: group, Name: group, Scope: "Workspace", ResourceType: "project"})
		data.Labels = append(data.Labels, domain.IssueLabel{ID: other, Name: other, Scope: "Workspace", ResourceType: "project"})
		for i := range count {
			id := fmt.Sprintf("child-!_%%-%02d", i)
			ids[id] = true
			data.Labels = append(data.Labels, domain.IssueLabel{ID: id, Name: id, GroupID: group, Scope: "Workspace", ResourceType: "project"})
		}
		data.Projects = append(data.Projects, domain.Project{ID: "label-target", Name: "target", LabelIDs: []string{"child-!_%-00", other, "child-!_%-15"}})
		data.Favorites = append(data.Favorites, domain.Favorite{ID: "fav-group", UserID: f.data.Viewer.ID, ResourceType: "label", ResourceID: group}, domain.Favorite{ID: "fav-child", UserID: f.data.Viewer.ID, ResourceType: "label", ResourceID: "child-!_%-05"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := prepareLabelBurstView(t, f)
	var catalog, canonical, labels int
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT field,record_key FROM metadata_catalog_relations WHERE") {
			catalog++
		}
		if strings.HasPrefix(q, "SELECT field,record_key FROM workspace_metadata_records WHERE") && strings.Contains(q, "LIKE") {
			canonical++
		}
	})
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type != "label_group.deleted" || e.AggregateID != group {
			t.Errorf("unexpected group event %s", e.Type)
		}
		var fields struct {
			LabelIDs []string `json:"labelIds"`
		}
		if json.Unmarshal(e.Payload, &fields) != nil || len(fields.LabelIDs) != count {
			t.Error("wrong group event payload")
		}
		events++
	})
	err := view.MutateLabelDeletion(observed, workspace, "label_group.deleted", group, true, func(data *domain.Bootstrap) error {
		callbacks++
		if len(data.LabelGroups) != 1 || data.LabelGroups[0].ID != group || len(data.Labels) != count {
			return errors.New("group projection changed")
		}
		data.LabelGroups = nil
		data.Labels = nil
		for i := range data.Projects {
			labels++
			data.Projects[i].LabelIDs = slices.DeleteFunc(data.Projects[i].LabelIDs, func(id string) bool { return ids[id] })
		}
		data.Favorites = slices.DeleteFunc(data.Favorites, func(v domain.Favorite) bool {
			return v.ResourceType == "label" && (v.ResourceID == group || ids[v.ResourceID])
		})
		return nil
	})
	if err != nil || events != 1 || labels != 1 || callbacks != 4 {
		t.Fatalf("callbacks=%d projects=%d events=%d err=%v", callbacks, labels, events, err)
	}
	if canonical != 2 || catalog != 1 {
		t.Errorf("group candidate scans: canonical=%d catalog=%d want 2/1", canonical, catalog)
	}
	installed := scaleColdTeamNative(t, view, workspace)
	fresh := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, workspace), workspace)
	for _, image := range []*domain.Bootstrap{&installed, &fresh} {
		if slices.ContainsFunc(image.Labels, func(l domain.IssueLabel) bool { return ids[l.ID] }) ||
			slices.ContainsFunc(image.LabelGroups, func(g domain.LabelGroup) bool { return g.ID == group }) ||
			slices.ContainsFunc(image.Favorites, func(v domain.Favorite) bool { return v.ID == "fav-group" || v.ID == "fav-child" }) {
			t.Fatal("group deletion did not remove all references")
		}
		i := slices.IndexFunc(image.Projects, func(p domain.Project) bool { return p.ID == "label-target" })
		if i < 0 || !slices.Equal(image.Projects[i].LabelIDs, []string{other}) {
			t.Fatal("surviving label changed")
		}
	}
}

func TestPointLabelDeletePatchFirstOccurrence(t *testing.T) {
	ctx := t.Context()
	id := strings.Repeat("x", 191)
	labels := []domain.IssueLabel{{ID: id + "more"}, {ID: id}, {ID: "a"}, {ID: "missing-other"}, {ID: "a", Name: "duplicate"}, {ID: "b"}, {ID: ""}}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Labels: labels}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	for _, tc := range []struct {
		name string
		keys []string
		keep []int
	}{
		{"group", []string{"b", "", id, "missing", "a"}, []int{0, 3, 4}},
		{"missing", []string{"absent"}, []int{0, 1, 2, 3, 4, 5, 6}},
		{"duplicate requests", []string{"a", "a"}, []int{0, 1, 3, 5, 6}},
		{"legacy", []string{id + "more", "a"}, []int{1, 3, 4, 5, 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var patches []metadataLogicalRecordPatch
			for _, key := range tc.keys {
				patches = append(patches, metadataLogicalRecordPatch{key: metadataRecordKey{"labels", key}})
			}
			result, err := metadataLogicalPatchRecords(ctx, source, patches)
			if err != nil {
				t.Fatal(err)
			}
			defer result.Release()
			got, err := result.Select(ctx, MetadataRecordScope{Fields: []string{"labels"}}, 2<<20)
			if err != nil {
				t.Fatal(err)
			}
			var expected []domain.IssueLabel
			for _, index := range tc.keep {
				expected = append(expected, labels[index])
			}
			if !reflect.DeepEqual(got.Labels, expected) {
				t.Errorf("labels differ: got %v want %v", got.Labels, expected)
			}
		})
	}
}

// A group of 16 children at the tail of the directory used to make
// 16 complete passes over its prefix. Measure actual frame reads before
// materializing the result. Neither path needs to decode the label bodies.
func TestPointLabelDeletePatchReadBound(t *testing.T) {
	ctx := t.Context()
	var data domain.Bootstrap
	const count, remove = 128, 16
	var patches []metadataLogicalRecordPatch
	for i := range count {
		id := fmt.Sprintf("label-%04d", i)
		data.Labels = append(data.Labels, domain.IssueLabel{ID: id, Name: id})
		if i >= count-remove {
			patches = append(patches, metadataLogicalRecordPatch{key: metadataRecordKey{"labels", id}})
		}
	}
	source, err := captureMetadataLogicalSource(ctx, data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("labels")
	key, ok := coldFrameKeyOf(source.fields[field])
	if !ok {
		t.Fatal("missing frame key")
	}
	image := &coldDecodedImage{fields: make([]coldDecodedField, len(source.fields))}
	image.fields[field] = coldDecodedField{key: key, keyed: true, value: reflect.ValueOf(data.Labels), ordinals: &recordOrdinalIndex{}}
	counts := CountMetadataReadsForTesting()
	defer metadataLogicalSpoolCounting.Store(false)
	for _, mode := range []string{"cached", "stale", "cold"} {
		request := ctx
		if mode != "cold" {
			if mode == "stale" {
				image.fields[field].key.patches++
			}
			request = withResidentRecordOrdinals(ctx, image)
		}
		start := counts()
		result, err := metadataLogicalPatchRecords(request, source, patches)
		if err != nil {
			t.Fatal(err)
		}
		end := counts()
		reads := end.SpoolReads - start.SpoolReads
		decoded := end.DecodedBytes - start.DecodedBytes
		t.Logf("label patch %s: spool reads=%d decoded=%d", mode, reads, decoded)
		if reads > 4*count+128 || decoded != 0 {
			t.Errorf("unbounded group patch %s: reads=%d decoded=%d", mode, reads, decoded)
		}
		got, err := result.Select(ctx, MetadataRecordScope{Fields: []string{"labels"}}, 2<<20)
		result.Release()
		if err != nil || !reflect.DeepEqual(got.Labels, data.Labels[:count-remove]) {
			t.Fatalf("group patch %s failed: err=%v labels=%d", mode, err, len(got.Labels))
		}
	}
}

func TestPointLabelDeleteAfterUnrelatedPeerCommit(t *testing.T) {
	peer, labels := labelBurstFixture(t, 2)
	ctx, workspace := t.Context(), peer.data.Workspace.URLKey
	view := prepareLabelBurstView(t, peer)
	if err := peer.MutateWorkspace(WithColdWork(ctx, "unrelated directory commit"), workspace, "label.updated", labels[1].ID, nil, func(d *domain.Bootstrap) error {
		for i := range d.Labels {
			if d.Labels[i].ID == labels[1].ID {
				d.Labels[i].Name = "peer name"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(ctx, peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("expected lagging replica: %v", err)
	}
	var trace WorkspaceReloadTrace
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	beforeDelta, beforeFull := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	err = view.MutateLabelDeletion(WithWorkspaceReloadTrace(ContextWithActor(ctx, peer.data.Viewer), &trace), workspace, "label.deleted", labels[0].ID, false, func(d *domain.Bootstrap) error {
		callbacks++
		return removeTestLabel(labels[0].ID)(d)
	})
	if err != nil || callbacks != 1 || events != 1 || trace.DeltaAttempts+trace.FullAttempts != 0 || beforeDelta != residentReloadIncrementals.Load() || beforeFull != residentReloadFulls.Load() {
		t.Fatalf("callbacks=%d events=%d err=%v trace=%+v", callbacks, events, err, trace)
	}
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	if !source.behind.Load() {
		t.Fatal("partial installation lost its lag marker")
	}
	next, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"labels"}}, 2<<20)
	if err != nil || slices.ContainsFunc(next.Labels, func(l domain.IssueLabel) bool { return l.ID == labels[0].ID }) {
		t.Fatalf("missing local label removal: %v", err)
	}
	var eventsStored int
	if err := peer.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='label.deleted' AND aggregate_id=?", peer.data.Workspace.ID, labels[0].ID).Scan(&eventsStored); err != nil || eventsStored != 1 {
		t.Fatalf("stored events=%d err=%v", eventsStored, err)
	}
}

// A catalog page ends after 100 relation rows. Split a key across that
// boundary and refer to it again from the second batch of lookup IDs.
func TestPointLabelDeleteCatalogPages(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view := prepareLabelBurstView(t, f)
	tx := beginFenceTx(t, view)
	defer tx.Rollback()
	ctx := t.Context()
	work := &ResourceRead{store: view}
	defer work.Close()
	ids := make([]string, MetadataRecordBatchMaxKeys+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("page-label-%03d", i)
	}
	const n = 35
	for i := range n {
		key := fmt.Sprintf("page-project-%03d", i)
		labels := ids[:3]
		if i == 1 {
			labels = ids[MetadataRecordBatchMaxKeys:]
		}
		if i == 0 {
			labels = append(slices.Clone(labels), ids[MetadataRecordBatchMaxKeys])
		}
		journalScalePut(t, tx, workspace, "projects", key, domain.Project{ID: key, LabelIDs: labels})
		for _, id := range labels {
			if _, err := tx.ExecContext(ctx, metadataCatalogRelationInsert+"(?,?,?,?,?,?)"+metadataCatalogRelationConflict, workspace, "projects", key, "labelIds", metadataFingerprint([]byte(id)), id); err != nil {
				t.Fatal(err)
			}
		}
	}
	pages, checks := 0, 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT field,record_key FROM metadata_catalog_relations WHERE") {
			if strings.Contains(q, " LIMIT 100") {
				pages++
			} else {
				checks++
			}
		}
	})
	visits := map[string]int{}
	var order []string
	err := visitLabelReferenceCandidates(observed, tx, workspace, []string{"projects"}, ids, true, func(k metadataRecordKey, _ metadataRecord, _ func([]byte)) error {
		visits[k.key]++
		order = append(order, k.key)
		return nil
	}, work)
	if f.dialect == "postgres" && (!slices.IsSorted(order) || checks != 1) {
		t.Fatalf("checks=%d order=%v", checks, order)
	}
	if err != nil || pages != 3 || len(visits) != n {
		t.Fatalf("pages=%d unique=%d err=%v", pages, len(visits), err)
	}
	for i := range n {
		if got := visits[fmt.Sprintf("page-project-%03d", i)]; got != 1 {
			t.Errorf("project %d visits=%d", i, got)
		}
	}
}

// Simulate a changed grant after the snapshot succeeded and after the
// deletion staged its own SQL. SQLite cannot admit a second writer here,
// so advance the observed version inside the transaction on every backend.
func TestPointLabelDeleteFinalAuthorization(t *testing.T) {
	f, labels := labelBurstFixture(t, 1)
	view := prepareLabelBurstView(t, f)
	ctx, workspace, id := t.Context(), f.data.Workspace.URLKey, labels[0].ID
	checks, injections := 0, 0
	request := WithLabelDeletionAuthorization(ContextWithActor(ctx, f.data.Viewer), LabelDeletionAuthorization{
		WorkspaceID: f.data.Workspace.ID, PrincipalID: f.data.Viewer.ID,
		Check: func(context.Context, domain.Bootstrap, IssueRecordAccess) error {
			checks++
			return nil
		},
	})
	view.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.labelDeletionWorkspace == workspace {
			injections++
			_, tx.writeErr = tx.Tx.ExecContext(ctx, rewriteSQL("UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", tx.dialect), f.data.Workspace.ID)
		}
	}})
	defer view.db.commitHooks.Store(nil)
	err := view.MutateLabelDeletion(request, workspace, "label.deleted", id, false, removeTestLabel(id))
	if checks != 1 || injections != 1 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("checks=%d injections=%d deletion=%v", checks, injections, err)
	}
	var rows, tombstones, jobs int
	if err := f.db.QueryRowContext(ctx, `SELECT
  (SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?),
  (SELECT COUNT(*) FROM issue_label_tombstones WHERE workspace_key=? AND label_id=?),
  (SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?)`,
		workspace, id, workspace, id, workspace, PostCommitCascadeIssueLabels).Scan(&rows, &tombstones, &jobs); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || tombstones != 0 || jobs != 0 {
		t.Fatalf("stale grant committed rows=%d tombstones=%d jobs=%d", rows, tombstones, jobs)
	}
}

// Session policy runs after loading the snapshot. Its aggregate must fit the
// existing scratch and leave both scratch and retained rows to Close.
func TestPointLabelDeleteSessionScratch(t *testing.T) {
	f, _ := labelBurstFixture(t, 1)
	viewer, workspace := f.data.Viewer, f.data.Workspace.URLKey
	_, token, err := f.createSession(t.Context(), viewer)
	if err != nil {
		t.Fatal(err)
	}
	view := prepareLabelBurstView(t, f)
	for _, tc := range []struct {
		name string
		want error
	}{
		{"success", nil},
		{"denied", ErrAuthForbidden},
		{"cancelled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := view.MetadataWorkUsedForTesting()
			checked := false
			request := WithLabelDeletionAuthorization(ContextWithActor(ctx, viewer), LabelDeletionAuthorization{
				WorkspaceID: f.data.Workspace.ID, PrincipalID: viewer.ID,
				SessionToken: token, SessionUserID: viewer.ID,
				Check: func(snapshot context.Context, _ domain.Bootstrap, _ IssueRecordAccess) error {
					auth, err := view.SessionAuthentication(snapshot, token)
					if err != nil {
						return err
					}
					held := view.MetadataWorkUsedForTesting()
					view.MetadataWorkPeakForTesting()
					if _, _, err := view.AuthenticationProviderPolicy(snapshot, workspace, auth); err != nil {
						return err
					}
					if peak := view.MetadataWorkPeakForTesting(); held-before < 2<<20 || peak != held {
						t.Fatalf("work before=%d snapshot=%d provider peak=%d", before, held, peak)
					}
					checked = true
					if tc.want == context.Canceled {
						cancel()
						return snapshot.Err()
					}
					return tc.want
				},
			})
			proof, err := view.labelDeletionProof(request, workspace)
			if !checked || !errors.Is(err, tc.want) || (proof != nil) != (tc.want == nil) {
				t.Fatalf("checked=%t proof=%t err=%v", checked, proof != nil, err)
			}
			if after := view.MetadataWorkUsedForTesting(); after != before {
				t.Fatalf("work before=%d after close=%d", before, after)
			}
		})
	}
}

func logLabelDeletionDeadlock(t *testing.T, f scaleFixture) {
	t.Helper()
	var engine, name, status string
	if err := f.db.QueryRowContext(t.Context(), "SHOW ENGINE INNODB STATUS").Scan(&engine, &name, &status); err != nil {
		t.Logf("InnoDB deadlock report unavailable: %v", err)
		return
	}
	const heading = "LATEST DETECTED DEADLOCK"
	_, section, found := strings.Cut(status, heading)
	report, _, end := strings.Cut(section, "\n------------\nTRANSACTIONS\n")
	if !found || !end {
		t.Log("no complete InnoDB deadlock section")
		return
	}
	t.Log(heading + report)
}

func TestLabelGroupDeletionFirstCandidateLock(t *testing.T) {
	for _, name := range []string{"empty-first-chunk", "z-to-a"} {
		t.Run(name, func(t *testing.T) {
			reversed := name == "z-to-a"
			f := journalScaleDatabase(t)
			ws := f.data.Workspace.URLKey
			const group = "chunk-group"
			const count = MetadataRecordBatchMaxKeys + 1
			label := func(i int) string { return fmt.Sprintf("chunk-child-%03d", i) }
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "group delete fixture"), ws, "test.seed_group", group, nil, func(d *domain.Bootstrap) error {
				d.LabelGroups = append(d.LabelGroups, domain.LabelGroup{ID: group, Name: group, Scope: "Workspace", ResourceType: "project"})
				for i := range count {
					d.Labels = append(d.Labels, domain.IssueLabel{ID: label(i), Name: label(i), GroupID: group, Scope: "Workspace", ResourceType: "project"})
				}
				d.Projects = append(d.Projects, domain.Project{ID: "a", Name: "A", LabelIDs: []string{label(count - 1)}})
				if reversed {
					d.Projects = append(d.Projects, domain.Project{ID: "z", Name: "Z", LabelIDs: []string{label(0)}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := prepareLabelBurstView(t, f)
			peer := coldIncrementalReloadedView(t, f, ws)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			attempts, scans := 0, 0
			var visited []string
			remove := func(d *domain.Bootstrap) error {
				if len(d.LabelGroups) != 1 || d.LabelGroups[0].ID != group || len(d.Labels) != count {
					return errors.New("missing group or children")
				}
				d.LabelGroups, d.Labels = nil, nil
				if len(d.Projects) == 0 {
					attempts++
				}
				for i := range d.Projects {
					visited = append(visited, d.Projects[i].ID)
					d.Projects[i].LabelIDs = nil
				}
				return nil
			}

			// Hold the peer's project lock until the database reports a wait
			// or the deletion rolls back and reaches its retry backoff.
			edit, editTrace := newMutationTrace(summaryEditContext(ctx, f.data.Viewer), time.Now())
			request, deleteTrace := newMutationTrace(ctx, time.Now())
			done, resume := make(chan struct{}), make(chan struct{})
			var deleteErr, firstStampErr error
			var firstStamp *metadataCommitStamp
			started := false
			if f.dialect == "mysql" {
				wait := fixtureLockWait(t, ctx, f.SQLiteStore)
				target := make(chan bool, 1)
				var firstTx *sqlTx
				prior := f.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
					if mutationTraceFrom(tx.context()) == deleteTrace && attempts == 1 {
						firstTx, firstStamp = tx, tx.metadataCommitStamps[ws]
					}
				}})
				defer f.db.commitHooks.Store(prior)
				request = WithSQLStatementArgsObserverForTesting(request, func(q string, args []any) {
					// The retry loop consumes the error. Run the same check on a
					// private capture at the final SELECT, after revision writes.
					if firstTx != nil && firstStamp != nil && strings.HasPrefix(q, "SELECT "+metadataStampColumns) {
						stamp := *firstStamp
						probe := sqlTx{Tx: firstTx.Tx, dialect: firstTx.dialect, ctx: ctx,
							metadataCommitStamps: map[string]*metadataCommitStamp{ws: &stamp}}
						firstTx = nil
						firstStampErr = probe.readMetadataCommitStamps()
					}
					if strings.HasPrefix(q, "SELECT field,record_key FROM metadata_catalog_relations WHERE") {
						scans++
					}
					if strings.HasPrefix(q, "SELECT octet_length(data) FROM workspace_metadata_records ") && strings.Contains(q, " FOR UPDATE") &&
						len(args) == 3 && args[1] == "projects" && args[2] == "a" && attempts == 1 {
						target <- strings.HasSuffix(q, " NOWAIT")
					}
				})
				probe := &refreshWaitProbe{Context: request, match: ".concurrentWriteBackoff", ready: make(chan struct{}), resume: resume}
				edit = WithSQLStatementObserver(edit, func(q string) {
					if started || !strings.HasPrefix(q, "UPDATE workspace_metadata_records SET data=") {
						return
					}
					started = true
					go func() {
						defer close(done)
						deleteErr = view.MutateLabelDeletion(probe, ws, "label_group.deleted", group, true, remove)
					}()
					select {
					case nowait := <-target:
						if nowait != reversed {
							t.Errorf("first lock on a used NOWAIT=%t", nowait)
							return
						}
					case <-done:
						t.Errorf("delete ended before locking a: %v", deleteErr)
						return
					case <-ctx.Done():
						t.Error(ctx.Err())
						return
					}
					if !reversed {
						if !wait(done) {
							t.Error("delete did not wait for the first project")
						}
						return
					}
					select {
					case <-probe.ready:
					case <-done:
						t.Errorf("expected a retry, got %v", deleteErr)
					case <-ctx.Done():
						t.Error(ctx.Err())
					}
				})
			}
			summary := "peer edit"
			scope := MetadataRecordScope{Write: []RecordKey{{"projects", "a"}}}
			handled, err := peer.TryProjectSummary(edit, ws, f.data.Workspace.ID, "a", domain.ProjectMutationInput{Summary: &summary}, scope, func(d *domain.Bootstrap) error {
				d.Projects[0].Summary = summary
				d.Projects[0].UpdatedAt = time.Now().UTC()
				return nil
			})
			close(resume)
			if started {
				<-done
			} else if f.dialect == "mysql" {
				t.Errorf("summary did not reach its project patch: handled=%t err=%v", handled, err)
			} else {
				// The other dialects check the same committed result in sequence.
				deleteErr = view.MutateLabelDeletion(ctx, ws, "label_group.deleted", group, true, remove)
			}
			if f.dialect == "mysql" {
				deadlock := databaseDeadlock(err) || databaseDeadlock(deleteErr) || databaseDeadlock(firstStampErr)
				retries := 0
				for _, stage := range deleteTrace.stages {
					if stage.name == "retry" {
						retries++
					}
				}
				for _, stage := range slices.Concat(editTrace.stages, deleteTrace.stages) {
					deadlock = deadlock || stage.name == "deadlock-retry"
				}
				if deadlock {
					logLabelDeletionDeadlock(t, f)
					t.Fatalf("MySQL deadlock (1213): summary=%v deletion=%v first stamp error=%v", err, deleteErr, firstStampErr)
				}
				if firstStampErr != nil {
					t.Logf("first deletion attempt failed the metadata stamp check: %v", firstStampErr)
				} else if retries != 0 {
					t.Logf("first deletion attempt retried with %v without a stamp conflict", ErrConcurrentWrite)
				}
				want, order := 1, []string{"a"}
				if reversed {
					want, order = 2, []string{"z", "z", "a"}
				} else if attempts == 2 && firstStamp != nil && firstStamp.base != nil && errors.Is(firstStampErr, ErrConcurrentWrite) {
					// Only the peer's single metadata advance can invalidate this base.
					base := firstStamp.base.revision
					expected := fmt.Sprintf("%v: logical base %d, final queued advance 1, observed %d", ErrConcurrentWrite, base, base+2)
					if firstStampErr.Error() == expected && !firstStamp.ready && firstStamp.value == (copyStamp{}) {
						want, order = 2, []string{"a", "a"}
					}
				}
				if attempts != want || retries != want-1 || scans != 2*want || !slices.Equal(visited, order) {
					t.Errorf("attempts=%d retries=%d catalog scans=%d visits=%v", attempts, retries, scans, visited)
				}
			}
			if !handled || err != nil || deleteErr != nil {
				t.Fatalf("summary handled=%t err=%v delete=%v", handled, err, deleteErr)
			}
			var events, remaining int
			if err := f.db.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='label_group.deleted' AND aggregate_id=?),
				(SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND ((field='labelGroups' AND record_key=?) OR (field='labels' AND record_key LIKE 'chunk-child-%')))`,
				f.data.Workspace.ID, group, ws, group).Scan(&events, &remaining); err != nil || events != 1 || remaining != 0 {
				t.Fatalf("events=%d remaining=%d err=%v", events, remaining, err)
			}
			if a := documentPointStoredProject(t, f, "a"); a.Summary != summary || len(a.LabelIDs) != 0 {
				t.Fatal("expected the peer edit and label removal on a")
			}
			if reversed && len(documentPointStoredProject(t, f, "z").LabelIDs) != 0 {
				t.Fatal("expected label removal on z")
			}
		})
	}
}

func TestLabelReferenceChunkLocks(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("later-rows-%d", n), func(t *testing.T) {
			ids := make([]string, MetadataRecordBatchMaxKeys+1)
			for i := range ids {
				ids[i] = fmt.Sprintf("chunk-%d-label-%03d", n, i)
			}
			seed := beginFenceTx(t, f.SQLiteStore)
			put := func(key, label string) {
				journalScalePut(t, seed, ws, "projects", key, domain.Project{ID: key, LabelIDs: []string{label}})
			}
			put("z", ids[0])
			put("zz", ids[0])
			for _, key := range []string{"a", "b"}[:n] {
				put(key, ids[len(ids)-1])
			}
			if err := seed.Commit(); err != nil {
				t.Fatal(err)
			}
			tx := beginFenceTx(t, f.SQLiteStore)
			work := &ResourceRead{store: f.SQLiteStore}
			defer work.Close()
			var visited []string
			locks := 0
			ctx := WithSQLStatementObserver(t.Context(), func(q string) {
				if f.dialect == "mysql" && strings.Contains(q, " FOR UPDATE") {
					locks++
					if strings.HasSuffix(q, " NOWAIT") != (locks > 1) {
						t.Fatalf("unexpected lock for chunk %d: %s", locks, q)
					}
				}
			})
			err := visitLabelReferenceCandidates(ctx, tx, ws, []string{"projects"}, ids, false, func(k metadataRecordKey, _ metadataRecord, _ func([]byte)) error {
				visited = append(visited, k.key)
				if f.dialect == "mysql" && len(visited) == 2 {
					peer := beginFenceTx(t, f.SQLiteStore)
					var one int
					if err := peer.QueryRowContext(t.Context(), "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key='a' FOR UPDATE NOWAIT", ws).Scan(&one); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}, work)
			if f.dialect == "mysql" {
				if locks != 2 || !errors.Is(err, ErrConcurrentWrite) || !slices.Equal(visited, []string{"z", "zz"}) {
					t.Fatalf("locks=%d visited=%v conflict=%v", locks, visited, err)
				}
			} else if err != nil || len(visited) != 2+n {
				t.Fatalf("visited=%v err=%v", visited, err)
			}
		})
	}
}

func TestLabelReferencePageLockOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	workspace := f.data.Workspace.URLKey
	const label = "page-order-label"
	for i := range 101 {
		id := fmt.Sprintf("page-%c-%03d", "aZ"[i%2], i)
		journalScalePut(t, tx, workspace, "projects", id, domain.Project{ID: id, LabelIDs: []string{label}})
	}
	for _, work := range []*ResourceRead{nil, {store: f.SQLiteStore}} {
		if work != nil {
			defer work.Close()
		}
		var pages int
		var lockArgs, bodyArgs []int
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if strings.Contains(q, " LIMIT 100") {
				pages++
				cursor, order := "(field>? OR (field=? AND record_key>?))", "ORDER BY field,record_key LIMIT 100"
				if f.dialect == "postgres" {
					cursor = "(field,record_key)>(?,?)"
				}
				if !strings.Contains(q, cursor) || !strings.Contains(q, order) || strings.Contains(q, "COLLATE") || strings.HasSuffix(q, " FOR UPDATE") != (work == nil && f.dialect == "mysql") {
					t.Errorf("unexpected candidate page %s", q)
				}
			}
			if strings.Contains(q, "(field,record_key) IN (") {
				order := " ORDER BY field,record_key"
				if f.dialect == "postgres" {
					order = ` ORDER BY field COLLATE "C",record_key COLLATE "C"`
				}
				if work != nil && strings.HasPrefix(q, "SELECT field,record_key,collection_order,data") {
					bodyArgs = append(bodyArgs, len(args))
				} else {
					lockArgs = append(lockArgs, len(args))
					if f.dialect != "sqlite" {
						order += " FOR UPDATE"
					}
					if f.dialect == "mysql" && !strings.Contains(q, " FORCE INDEX (PRIMARY)") {
						t.Error("expected primary key lock order")
					}
				}
				if !strings.HasSuffix(q, order) {
					t.Errorf("unexpected page query %s (%d arguments)", q, len(args))
				}
			}
		})
		var visited []string
		err := visitLabelReferenceCandidates(ctx, tx, workspace, []string{"projects"}, []string{label}, false, func(key metadataRecordKey, row metadataRecord, _ func([]byte)) error {
			var project domain.Project
			if err := json.Unmarshal(row.data, &project); err != nil {
				return err
			}
			if project.ID != key.key {
				t.Fatalf("wrong project for %s", key.key)
			}
			visited = append(visited, key.key)
			return nil
		}, work)
		var wantArgs, wantBodies []int
		if work != nil {
			wantArgs, wantBodies = []int{201}, []int{201}
		}
		if f.dialect == "postgres" {
			wantArgs = []int{202, 4} // Workspace, one pair per key and the label pattern.
		}
		if err != nil || pages != 2 || !slices.Equal(lockArgs, wantArgs) || !slices.Equal(bodyArgs, wantBodies) || len(visited) != 101 {
			t.Fatalf("pages=%d lock arguments=%v body arguments=%v visits=%d err=%v", pages, lockArgs, bodyArgs, len(visited), err)
		}
		if f.dialect == "postgres" && !slices.IsSorted(visited) {
			t.Fatal("page sequence not in byte order")
		}
		slices.Sort(visited)
		if len(slices.Compact(visited)) != 101 {
			t.Fatal("duplicate page visit")
		}
	}
}

func TestLabelDeletionRechecksMovedEpoch(t *testing.T) {
	for _, mode := range []string{"unchanged", "revoked", "continuous"} {
		t.Run(mode, func(t *testing.T) {
			f, labels := labelBurstFixture(t, 1)
			view := prepareLabelBurstView(t, f)
			ws, id, actor := f.data.Workspace.URLKey, labels[0].ID, f.data.Viewer
			checks, events, locks, inserts := 0, 0, 0, 0
			view.SetRealtimeSink(func(string, domain.RealtimeEvent) { events++ })
			ctx := WithLabelDeletionAuthorization(ContextWithActor(t.Context(), actor), LabelDeletionAuthorization{
				WorkspaceID: f.data.Workspace.ID, PrincipalID: actor.ID,
				Check: func(context.Context, domain.Bootstrap, IssueRecordAccess) error {
					checks++
					if checks == 1 || mode == "continuous" {
						// The proof already holds its snapshot. Change the live epoch.
						advanceCommentEpoch(t, t.Context(), f)
					} else if mode == "revoked" {
						return ErrAuthForbidden
					}
					return nil
				},
			})
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "SELECT epoch,") && strings.Contains(q, "FROM workspace_authz_epochs WHERE workspace_id=?") {
					if view.dialect != "sqlite" && !strings.HasSuffix(q, " FOR SHARE") {
						t.Error("expected a shared epoch lock")
					}
					locks++
				}
				if strings.HasPrefix(q, "INSERT INTO domain_events(") {
					inserts++
					if locks != checks {
						t.Error("event inserted before the epoch check")
					}
				}
			})
			err := view.MutateLabelDeletion(ctx, ws, "label.deleted", id, false, removeTestLabel(id))
			wantChecks, wantEvents, wantErr := 2, 1, error(nil)
			switch mode {
			case "revoked":
				wantEvents, wantErr = 0, ErrAuthForbidden
			case "continuous":
				wantChecks, wantEvents, wantErr = fullMutationAttempts, 0, ErrDatabaseWriteBusy
			}
			if !errors.Is(err, wantErr) || checks != wantChecks || inserts != wantEvents || events != wantEvents {
				t.Fatalf("checks=%d locks=%d inserts=%d events=%d err=%v", checks, locks, inserts, events, err)
			}
		})
	}
}

func TestLabelDeletionSavedViewPostimage(t *testing.T) {
	f, labels := labelBurstFixture(t, 1)
	ctx, ws, id := t.Context(), f.data.Workspace.URLKey, labels[0].ID
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	name := "v\x001"
	if f.dialect == "postgres" {
		name = "v1" // PostgreSQL cannot store a record with a NUL.
	}
	view := domain.SavedView{ID: "view-label", Name: name, Filters: json.RawMessage(`{"labelIds":["` + id + `"]}`)}
	journalScalePut(t, tx, ws, "savedViews", view.ID, view)
	_, changes, _, err := f.labelDeletionWrite(ctx, tx, ws, "label.deleted", id, false, func(data *domain.Bootstrap) error {
		data.Labels = nil
		if len(data.SavedViews) != 0 {
			data.SavedViews[0].Filters = json.RawMessage(`{}`)
		}
		return nil
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='savedViews' AND record_key=?", ws, view.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored domain.SavedView
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Name != "v1" || string(stored.Filters) != "{}" {
		t.Fatalf("stored name=%q filters=%s err=%v", stored.Name, stored.Filters, err)
	}
	if string(changes["savedViews"][view.ID]) != string(raw) {
		t.Fatal("published saved view differs from the stored row")
	}
}

// Count the actual key ranges returned by discovery. A LIMIT alone bounds
// the result but cannot prove that each page continues in index order.
func TestLabelReferenceDiscovery(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	const label = "discovery-label"
	const total = 1001
	id := func(i int) string { return fmt.Sprintf("discovery-%c-%04d", "Za"[i%2], i) }
	put := func(t *testing.T, tx *sqlTx, key string) {
		t.Helper()
		journalScalePut(t, tx, ws, "projects", key, domain.Project{ID: key, LabelIDs: []string{label}})
		if _, err := tx.ExecContext(t.Context(), metadataCatalogRelationInsert+"(?,?,?,?,?,?)"+metadataCatalogRelationConflict, ws, "projects", key, "labelIds", metadataFingerprint([]byte(label)), label); err != nil {
			t.Fatal(err)
		}
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	for i := range total {
		put(t, tx, id(i))
	}
	for _, indexed := range []bool{false, true} {
		table := "workspace_metadata_records"
		if indexed {
			table = "metadata_catalog_relations"
		}
		t.Run(table, func(t *testing.T) {
			work := &ResourceRead{store: f.SQLiteStore}
			defer work.Close()
			type statement struct {
				sql  string
				args []any
			}
			var pages []statement
			checks := 0
			locks := 0
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.HasSuffix(q, " FOR UPDATE") {
					locks++
				}
				if !strings.HasPrefix(q, "SELECT field,record_key FROM "+table+" WHERE") {
					return
				}
				stmt := statement{q, slices.Clone(args)}
				if !strings.Contains(q, " LIMIT 100") {
					checks++
					if locks != 11 || strings.Contains(q, " FOR ") {
						t.Error("expected one unlocked check after the last page lock")
					}
					return
				}
				if f.dialect == "postgres" && (locks != 0 || strings.Contains(q, "COLLATE") || !strings.Contains(q, "(field,record_key)>(?,?)") || !strings.HasSuffix(q, " ORDER BY field,record_key LIMIT 100")) {
					t.Errorf("expected an unlocked index walk before locks: %s", q)
				}
				pages = append(pages, stmt)
			})
			var visited []string
			err := visitLabelReferenceCandidates(ctx, tx, ws, []string{"projects"}, []string{label}, indexed, func(k metadataRecordKey, _ metadataRecord, _ func([]byte)) error {
				visited = append(visited, k.key)
				return nil
			}, work)
			if err != nil {
				t.Fatal(err)
			}
			if len(pages) != 11 || len(visited) != total {
				t.Fatalf("pages=%d visits=%d", len(pages), len(visited))
			}
			if f.dialect == "postgres" && (locks != 11 || checks != 1 || !slices.IsSorted(visited)) {
				t.Fatalf("lock pages=%d final checks=%d sorted=%t", locks, checks, slices.IsSorted(visited))
			}
			// Replay the observed reads on the unchanged fixture to count
			// returned rows and verify each cursor against its predecessor.
			last := metadataRecordKey{}
			seen := map[metadataRecordKey]bool{}
			for i, stmt := range pages {
				if f.dialect == "postgres" && (stmt.args[2] != last.field || stmt.args[3] != last.key) {
					t.Fatalf("page %d did not resume at %v", i, last)
				}
				batch, err := readLabelReferencePage(t.Context(), tx, stmt.sql, stmt.args, true)
				if err != nil || len(batch) != min(100, total-i*100) {
					t.Fatalf("page %d rows=%d error=%v", i, len(batch), err)
				}
				for _, row := range batch {
					if seen[row.key] {
						t.Fatalf("duplicate discovery %v", row.key)
					}
					seen[row.key] = true
					last = row.key
				}
			}
			if len(seen) != total {
				t.Fatalf("discovered %d keys", len(seen))
			}
			for _, key := range visited {
				k := metadataRecordKey{"projects", key}
				if !seen[k] {
					t.Fatalf("unexpected visit %v", k)
				}
				delete(seen, k)
			}
		})
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "postgres" {
		// Commit the seed first so a second connection can change a
		// matching row just before the first waiting lock.
		seed := beginFenceTx(t, f.SQLiteStore)
		for i := range 101 {
			put(t, seed, id(i))
		}
		if err := seed.Commit(); err != nil {
			t.Fatal(err)
		}
		for _, change := range []string{"added", "removed", "unlinked", "catalog unlinked"} {
			t.Run(change, func(t *testing.T) {
				tx := beginFenceTx(t, f.SQLiteStore)
				defer tx.Rollback()
				changed := false
				ctx := WithSQLStatementObserver(t.Context(), func(q string) {
					if changed || !strings.Contains(q, "workspace_metadata_records") || !strings.HasSuffix(q, " FOR UPDATE") {
						return
					}
					changed = true
					peer := beginFenceTx(t, f.SQLiteStore)
					switch change {
					case "added":
						put(t, peer, "zz-late-reference")
					case "removed":
						if _, err := peer.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, id(0)); err != nil {
							t.Fatal(err)
						}
					case "catalog unlinked":
						journalScalePut(t, peer, ws, "projects", id(2), domain.Project{ID: id(2)})
					case "unlinked":
						journalScalePut(t, peer, ws, "projects", id(1), domain.Project{ID: id(1)})
					}
					if err := peer.Commit(); err != nil {
						t.Fatal(err)
					}
				})
				work := &ResourceRead{store: f.SQLiteStore}
				defer work.Close()
				err := visitLabelReferenceCandidates(ctx, tx, ws, []string{"projects"}, []string{label}, change == "catalog unlinked", func(k metadataRecordKey, _ metadataRecord, _ func([]byte)) error {
					if change == "unlinked" && k.key == id(1) || change == "catalog unlinked" && k.key == id(2) {
						t.Error("visited unlinked project")
					}
					return nil
				}, work)
				if !changed || !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("peer committed=%t err=%v", changed, err)
				}
			})
		}
	}
}

func TestLabelDeletionNewProject(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	const label, project = "project-label", "new-project"
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "label.created", label, nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: label, Name: label, Scope: "Workspace", ResourceType: "project"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := prepareLabelBurstView(t, f)
	create := func() {
		t.Helper()
		err := view.CreateProjectRecord(ContextWithActor(ctx, f.data.Viewer), ws, domain.ProjectMutationInput{LabelIDs: []string{label}}, func(data *domain.Bootstrap, position *float64) (string, error) {
			data.Projects = []domain.Project{{ID: project, Name: project, Position: *position, LabelIDs: []string{label}}}
			return project, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if f.dialect == "sqlite" {
		// SQLite serializes the writes. Keep the directory the delete saw
		// and check the same candidate mismatch independently of locking.
		src, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		create()
		changes := map[string]map[string]json.RawMessage{"projects": {project: json.RawMessage(`{"id":"new-project","labelIds":[]}`)}}
		candidate, err := labelDeletionCandidate(ctx, src, src.Stamp(), changes)
		if candidate != nil {
			candidate.Release()
		}
		if !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("new project should retry deletion: %v", err)
		}
		return
	}
	created := false
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if !created && strings.HasPrefix(q, "SELECT field,record_key FROM ") && strings.Contains(q, " ORDER BY field,record_key LIMIT 100") {
			created = true
			create()
		}
	})
	err := view.MutateLabelDeletion(observed, ws, "label.deleted", label, false, removeTestLabel(label))
	if err != nil || !created {
		t.Fatalf("created=%t deletion=%v", created, err)
	}
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, project).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var got domain.Project
	if err := json.Unmarshal(raw, &got); err != nil || got.ID != project || len(got.LabelIDs) != 0 {
		t.Fatalf("project labels=%v err=%v", got.LabelIDs, err)
	}
}

func TestPointLabelDeleteOAuthScratch(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	viewer := f.data.Viewer
	key := &domain.APIKey{GrantType: "developer_token", OAuthClientID: "client-1"}
	before := view.MetadataWorkUsedForTesting()
	held := 0
	request := WithLabelDeletionAuthorization(ContextWithActor(t.Context(), viewer), LabelDeletionAuthorization{
		WorkspaceID: f.data.Workspace.ID, PrincipalID: viewer.ID, Key: key,
		Check: func(snapshot context.Context, _ domain.Bootstrap, _ IssueRecordAccess) error {
			held = view.MetadataWorkUsedForTesting()
			view.MetadataWorkPeakForTesting()
			home, found, err := view.LookupOAuthApplicationHome(snapshot, key.OAuthClientID)
			if err != nil || !found || home != workspace {
				t.Fatal("credential home", found, err)
			}
			return nil
		},
	})
	proof, err := view.labelDeletionProof(request, workspace)
	if err != nil || proof == nil || len(proof.versions) != 1 {
		t.Fatal("label authority", err)
	}
	if peak := view.MetadataWorkPeakForTesting(); held-before < 2<<20 || peak != held || view.MetadataWorkUsedForTesting() != before {
		t.Fatalf("work before=%d snapshot=%d peak=%d after=%d", before, held, peak, view.MetadataWorkUsedForTesting())
	}
}

func TestLabelDeletionAuthorizationPanicReleasesSlot(t *testing.T) {
	f, labels := labelBurstFixture(t, 1)
	view := prepareLabelBurstView(t, f)
	failure := errors.New("authorization panic")
	ctx := WithLabelDeletionAuthorization(ContextWithActor(t.Context(), f.data.Viewer), LabelDeletionAuthorization{
		WorkspaceID: f.data.Workspace.ID, PrincipalID: f.data.Viewer.ID,
		Check: func(context.Context, domain.Bootstrap, IssueRecordAccess) error {
			panic(failure)
		},
	})
	func() {
		defer func() {
			if got := recover(); got != failure {
				t.Fatalf("authorization panic = %v", got)
			}
		}()
		id := labels[0].ID
		_ = view.MutateLabelDeletion(ctx, f.data.Workspace.URLKey, "label.deleted", id, false, removeTestLabel(id))
	}()
	if !view.db.labelDeleteSlots.TryAcquire(view.db.labelDeleteLimit) {
		t.Fatal("authorization retained a deletion slot")
	}
	view.db.labelDeleteSlots.Release(view.db.labelDeleteLimit)
}
