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

func deleteKeyFixture(t *testing.T, variant string) (*issueDeleteFixture, *SQLiteStore, int) {
	t.Helper()
	f := newIssueDeleteFixture(t, nil)
	ctx, ws, id := t.Context(), f.data.Workspace.URLKey, f.selection.ID
	variant, family := strings.CutPrefix(variant, "family-")
	keys := []string{"A", "B", "X", "C", "D"}
	drops := 1
	if variant == "62" || variant == "63" {
		drops = 62
		if variant == "63" {
			drops++
		}
		keys = []string{"A"}
		for i := range drops {
			keys = append(keys, fmt.Sprintf("X%02d", i))
		}
		keys = append(keys, "D")
	}
	if err := f.store.MutateWorkspace(WithColdWork(ctx, "stored links"), ws, "test.links", id, nil, func(d *domain.Bootstrap) error {
		if family {
			child := d.Issues[0]
			child.ID, child.Identifier, child.Number, child.ParentID = "child", "CH-2", child.Number+1, &id
			d.Issues = append(d.Issues, child)
			d.Projects = append(d.Projects, domain.Project{ID: summaryProjectID, Name: "Summary", SlugID: "summary", CreatedAt: child.CreatedAt, UpdatedAt: child.UpdatedAt})
			// Give the trash prepend an order anchor in both layouts.
			d.Trash = []domain.TrashEntry{{ID: "previous", ResourceType: "issue", ResourceID: "prior", DeletedAt: child.CreatedAt}}
		}
		d.SLAEvents = nil
		for _, key := range keys {
			parent := "other"
			if strings.HasPrefix(key, "X") {
				parent = id
			}
			// Let the workspace writer choose the layout for unusable IDs.
			if variant == "duplicate" && key == "X" {
				key = "B"
			}
			if variant == "empty" && key == "B" {
				key = ""
			}
			d.SLAEvents = append(d.SLAEvents, domain.SLAEvent{ID: key, IssueID: parent, Type: "start"})
		}
		d.CustomerRequests = []domain.CustomerRequest{{ID: "request", CustomerID: "customer", IssueID: id}}
		d.Releases = []domain.Release{{ID: "release", SlugID: "release", IssueIDs: []string{id, "keep"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	switch variant {
	case "physical-duplicate", "physical-empty", "mismatch", "swapped":
		key, native, parent := "X", "B", id
		if variant == "physical-empty" {
			key, native, parent = "B", "", "other"
		}
		if variant == "mismatch" {
			key, native, parent = "C", "different", "other"
		}
		tx := beginFenceTx(t, f.store)
		defer tx.Rollback()
		if variant == "swapped" {
			key, native, parent = "B", "C", "other"
			journalScalePut(t, tx, ws, "slaEvents", "C", domain.SLAEvent{ID: "B", IssueID: parent, Type: "start"})
		}
		journalScalePut(t, tx, ws, "slaEvents", key, domain.SLAEvent{ID: native, IssueID: parent, Type: "start"})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	case "mixed":
		var raw []byte
		if err := f.store.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var root map[string]json.RawMessage
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatal(err)
		}
		root["slaEvents"] = json.RawMessage(`[{"id":"inline","issueId":"other","type":"start"}]`)
		raw, err := json.Marshal(root)
		if err != nil {
			t.Fatal(err)
		}
		putInlineRootFixture(t, scaleFixture{f.store, f.data}, string(raw))
	}
	if err := f.store.ReloadWorkspaceFromSQLForTesting(ctx, ws); err != nil {
		t.Fatal(err)
	}
	peer := documentPointView(t, scaleFixture{f.store.testViewOwner, f.data})
	peer.metadataResidency.requireCoverage = true
	var err error
	f.ctx, err = f.store.WithIssueDeleteSession(f.ctx, ws, f.data.Workspace.ID, f.token, f.selection, allowProjectFixtureMethod)
	if err != nil {
		t.Fatal(err)
	}
	return f, peer, drops
}

type deleteKeyResult struct {
	rows, releases, requests, events [][]string
	installed, applied               map[string]any
	links                            []RecordDelta
	live                             string
}

// Check the planner directly on synthetic rows. The workspace writer keeps
// duplicate and empty IDs inline in the end-to-end cases below.
func TestIssueDeleteStoredKeyFallback(t *testing.T) {
	for _, variant := range []string{"physical-duplicate", "physical-empty"} {
		t.Run(variant, func(t *testing.T) {
			f, _, _ := deleteKeyFixture(t, variant)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			old, err := f.store.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer old.Release()
			work := &ResourceRead{store: f.store}
			defer work.Close()
			p := issueDeleteImage{selection: f.selection, deleting: map[string]bool{f.selection.ID: true}}
			before, err := p.inputs(ctx, work, old)
			if err != nil || !slices.Equal(p.ordinals["slaEvents"], []int{2}) {
				t.Fatalf("selected SLA rows=%v err=%v", p.ordinals["slaEvents"], err)
			}
			after := before
			after.SLAEvents = nil
			next, err := p.image(ctx, work, old, before, after)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Release()
			tx := beginFenceTx(t, f.store)
			defer tx.Rollback()
			plan := legacyMetadataWritePlan{store: f.store, workspace: ws, baseStamp: old.Stamp(), keyState: old.fenceState.Load(), tx: tx, work: work, requested: next}
			field, _ := metadataFieldByName("slaEvents")
			selected := &legacyMetadataWriteField{field: field, before: old.fields[field.index], next: next.fields[field.index]}
			if plan.keyState == nil || !plan.keyState.fenceableCollection(field.name) || len(plan.keyState.records[field.name]) != 5 {
				t.Fatal("expected five physical SLA keys")
			}
			if ok, err := plan.pointHeaders(ctx, selected); err != nil || ok || len(selected.rows) != 0 {
				t.Fatalf("point plan=%t rows=%d err=%v", ok, len(selected.rows), err)
			}
			if err := plan.headers(ctx, selected); err != nil || !selected.full || !selected.changed || len(selected.rows) != 5 {
				t.Fatalf("complete plan=%t changed=%t rows=%d err=%v", selected.full, selected.changed, len(selected.rows), err)
			}
		})
	}
}

func deleteKeyWrite(t *testing.T, variant string, off bool) deleteKeyResult {
	t.Helper()
	f, peer, drops := deleteKeyFixture(t, variant)
	ws, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	if (variant == "duplicate" || variant == "empty") && rolloutCollectionShapes(t, f.store, ws)["slaEvents"] != "" {
		t.Fatal("expected inline SLA events before deletion")
	}
	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	defer cancel()
	head := scaleHeadOf(t, peer, workspaceID)
	out := deleteKeyResult{installed: map[string]any{}, applied: map[string]any{}}
	f.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.deleted" {
			f.events++
			out.live = string(event.Payload)
		}
	})
	prior := legacyMetadataPointPlansOff.Swap(off)
	defer legacyMetadataPointPlansOff.Store(prior)
	start := legacyMetadataPointPlans.Load()
	race := variant == "anchor" || variant == "interior"
	crossed := false
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if !race || crossed || !strings.Contains(q, "THEN record_key ELSE NULL END,collection_order FROM workspace_metadata_records WHERE") || len(args) < 2 || args[1] != "slaEvents" {
			return
		}
		if f.callbacks != 1 || !off && legacyMetadataPointPlans.Load()-start != 3 {
			t.Fatal("expected selected links and a prepared removal")
		}
		crossed = true
		// The deletion holds X. Commit a different row after selection and
		// before the first order lookup, on an independent transaction.
		tx, err := peer.db.BeginTx(ctx, peer.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if variant == "anchor" {
			if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='slaEvents' AND record_key='A'", ws); err != nil {
				t.Fatal(err)
			}
		} else {
			raw, err := json.Marshal(domain.SLAEvent{ID: "C", IssueID: "other", Type: "ended"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='slaEvents' AND record_key='C'", raw, ws); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	if err := f.remove(ctx, func(d *domain.Bootstrap) error {
		if len(d.SLAEvents) != drops || len(d.CustomerRequests) != 1 || len(d.Releases) != 1 {
			return fmt.Errorf("unexpected link selection")
		}
		d.SLAEvents = nil
		d.CustomerRequests[0].IssueID = ""
		d.Releases[0].IssueIDs = []string{"keep"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if race {
		if !crossed {
			t.Fatal("missed the order lookup")
		}
		f.check(t, 2, 1)
	} else {
		f.check(t, 1, 1)
		want := int64(2) // Only the request and release edits.
		if variant == "62" {
			want++
		}
		if off {
			want = 0
		}
		if got := legacyMetadataPointPlans.Load() - start; got != want {
			t.Errorf("point plans=%d want %d", got, want)
		}
	}
	page := loopStampJournal(t, peer, workspaceID, head)
	applied, err := peer.ApplyCommittedPage(t.Context(), workspaceID, page)
	if errors.Is(err, ErrPeerSnapshotRequired) {
		if err := peer.ReloadWorkspace(WithPeerInstall(t.Context()), ws); err != nil {
			t.Fatal(err)
		}
		applied, err = peer.ApplyCommittedPage(t.Context(), workspaceID, page)
	}
	if err != nil || applied != page.Next {
		t.Fatalf("peer application=%q err=%v", applied, err)
	}
	for _, change := range page.Transactions {
		for _, delta := range change.Records {
			switch delta.Key.Kind {
			case "slaEvents", "customerRequests", "releases":
				out.links = append(out.links, delta)
			}
		}
	}
	for _, name := range []string{"slaEvents", "customerRequests", "releases"} {
		for view, fields := range map[*SQLiteStore]map[string]any{f.store: out.installed, peer: out.applied} {
			value, err := projectLinkInstalledField(t, view, ws, name)
			if err != nil {
				t.Fatal(err)
			}
			fields[name] = value
		}
	}
	verify := beginFenceTx(t, f.store)
	defer verify.Rollback()
	out.rows = noticeResultRows(t, verify, ws, "SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('slaEvents','customerRequests','releases') ORDER BY field,collection_order,record_key")
	out.requests = noticeResultRows(t, verify, ws, "SELECT request_id,issue_id,customer_id,important,project_id FROM customer_request_filter_records WHERE workspace_key=? ORDER BY request_id")
	out.releases = noticeResultRows(t, verify, ws, "SELECT release_id,issue_id,pipeline_id,stage,status,released_at FROM release_issue_filter_records WHERE workspace_key=? ORDER BY release_id,issue_id")
	out.events = noticeResultRows(t, verify, workspaceID, "SELECT aggregate_id,payload FROM domain_events WHERE workspace_id=? AND event_type='issue.deleted'")
	if len(out.events) != 1 || len(out.requests) != 0 || len(out.releases) != 1 || out.releases[0][1] != "keep" {
		t.Fatalf("events=%v request links=%v release links=%v", out.events, out.requests, out.releases)
	}
	if race || variant == "duplicate" || variant == "empty" {
		want := []string{"A:start", "B:start", "C:start", "D:start"}
		if variant == "interior" {
			want[2] = "C:ended"
		}
		if variant == "anchor" {
			want = []string{"B:start", "C:start", "D:start"}
		}
		var got []string
		for _, row := range out.rows {
			if row[0] == "slaEvents" {
				var event domain.SLAEvent
				if err := json.Unmarshal([]byte(row[3]), &event); err != nil || event.ID != row[1] || event.IssueID != "other" {
					t.Fatalf("stored key=%q event=%q issue=%q err=%v", row[1], event.ID, event.IssueID, err)
				}
				got = append(got, event.ID+":"+event.Type)
			}
		}
		raw := inlineWriterField(t, f.store, ws, "slaEvents")
		if variant == "empty" {
			want[1] = ":start"
			var inline []domain.SLAEvent
			if err := json.Unmarshal(raw, &inline); err != nil || len(got) != 0 || rolloutCollectionShapes(t, f.store, ws)["slaEvents"] != "" {
				t.Fatalf("expected only inline SLA events, rows=%v err=%v", got, err)
			}
			for _, event := range inline {
				if event.IssueID != "other" {
					t.Fatalf("inline event %q linked to %q", event.ID, event.IssueID)
				}
				got = append(got, event.ID+":"+event.Type)
			}
		}
		var stored any
		if err := json.Unmarshal(raw, &stored); err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(stored, out.installed["slaEvents"]) || !reflect.DeepEqual(stored, out.applied["slaEvents"]) {
			t.Fatalf("surviving links=%v want %v err=%v", got, want, err)
		}
	}
	return out
}

func TestIssueDeleteMixedLinkRootOrder(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	for _, layout := range []string{"mixed", "rows"} {
		t.Run(layout, func(t *testing.T) {
			f, peer, _ := deleteKeyFixture(t, "family-"+layout)
			ws, mixed := f.data.Workspace.URLKey, layout == "mixed"
			if rolloutCollectionShapes(t, f.store, ws)["slaEvents"] != "array" {
				t.Fatal("expected array-backed SLA events")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			waitForPeer := fixtureLockWait(t, ctx, peer)
			edit, editTrace := newMutationTrace(summaryEditContext(ctx, f.data.Viewer), time.Now())
			remove, deleteTrace := newMutationTrace(f.ctx, time.Now())
			done := make(chan struct{})
			var editErr error
			var version, epoch, shared bool
			edit = WithSQLStatementObserver(edit, func(q string) {
				shared = shared || strings.Contains(q, "field='@core' AND record_key='root'") && strings.HasSuffix(q, " FOR SHARE")
			})
			remove = WithSQLStatementArgsObserverForTesting(remove, func(q string, args []any) {
				if !mixed && strings.Contains(q, "FROM workspace_states WHERE workspace_key=? FOR UPDATE") {
					t.Error("row-backed deletion locked the workspace root")
				}
				version = version || strings.Contains(q, "FROM record_versions WHERE") && strings.HasSuffix(q, " FOR UPDATE") &&
					len(args) == 3 && args[1] == "@core" && args[2] == "root"
				if epoch || q != "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE" {
					return
				}
				epoch = true
				// The conditional root SELECT runs for both layouts. Probe the actual lock.
				tx := beginFenceTx(t, peer)
				err := lockRows(ctx, tx, "SELECT workspace_key FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT", ws)
				tx.Rollback()
				if version != mixed || mixed && deleteLockError(err) != ErrConcurrentWrite || !mixed && err != nil {
					t.Fatalf("before epoch: root version locked=%t root probe=%v", version, err)
				}
				if mixed {
					go func() {
						defer close(done)
						editErr = editSummary(edit, peer, ws, "saved during deletion", nil)
					}()
					if !waitForPeer(done) {
						t.Errorf("summary did not wait for the root version: %v", editErr)
					}
				}
			})
			owner := &ResourceRead{store: f.store}
			defer owner.Close()
			err := f.store.DeleteIssueScoped(owner.metadataOutputContext(remove), ws, f.selection, map[string]string{"id": f.selection.ID},
				func(d domain.Bootstrap, _ domain.Issue) bool { return d.ViewerRole == "owner" },
				func(d *domain.Bootstrap, children []string) error {
					if len(children) != 1 || children[0] != "child" || len(d.Issues) != 2 || len(d.SLAEvents) != 1 || d.SLAEvents[0].ID != "X" {
						return errors.New("missing family or physical SLA link")
					}
					for _, issue := range d.Issues {
						d.Trash = append(d.Trash, domain.TrashEntry{ID: "trash_" + issue.ID, ResourceType: "issue", ResourceID: issue.ID, DeletedAt: issue.CreatedAt})
					}
					d.Issues, d.SLAEvents, d.CustomerRequests[0].IssueID, d.Releases[0].IssueIDs = nil, nil, "", []string{"keep"}
					return nil
				})
			if mixed && epoch {
				<-done
				if editErr != nil || !shared || documentPointStoredProject(t, scaleFixture{peer, f.data}, summaryProjectID).Summary != "saved during deletion" {
					t.Fatalf("summary shared root=%t err=%v", shared, editErr)
				}
			}
			for _, stage := range slices.Concat(deleteTrace.stages, editTrace.stages) {
				if stage.name == "deadlock-retry" {
					t.Fatal("writer retried a deadlock")
				}
			}
			if rows := countIssueRows(t, peer, ws); err != nil || !epoch || version != mixed || f.events != 1 || rows != 0 {
				t.Fatalf("epoch=%t root version=%t events=%d rows=%d deletion=%v", epoch, version, f.events, rows, err)
			}
		})
	}
}

func TestIssueDeleteStoredKeys(t *testing.T) {
	for _, variant := range []string{"duplicate", "empty", "mismatch", "swapped", "mixed", "62", "63", "anchor", "interior"} {
		if (variant == "anchor" || variant == "interior") && journalScaleDatabaseConfig(t).Driver == "sqlite" {
			continue // The two independent row writers require row locks.
		}
		t.Run(variant, func(t *testing.T) {
			complete := deleteKeyWrite(t, variant, true)
			point := deleteKeyWrite(t, variant, false)
			if !reflect.DeepEqual(complete, point) {
				t.Errorf("stored links, events or installed images differ: complete=%+v point=%+v", complete, point)
			}
		})
	}
}
