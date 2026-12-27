package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func deleteHeaderDatabase(t *testing.T, variant string, count int) (scaleFixture, *SQLiteStore) {
	t.Helper()
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(ctx, "deletion fixture"), ws, "test.links", "", nil, func(d *domain.Bootstrap) error {
		for _, name := range (&issueDeleteImage{}).extraFields() {
			index, _, _ := metadataLogicalField(name)
			reflect.ValueOf(d).Elem().Field(index).SetZero()
		}
		d.Trash = []domain.TrashEntry{{ID: "previous", ResourceType: "issue", ResourceID: "prior", DeletedAt: time.Unix(50, 0).UTC()}}
		if strings.HasPrefix(variant, "sequence") {
			at := time.Unix(90, 0).UTC()
			for i, id := range []string{"plain1", "plain2", "parent", "child"} {
				issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("DEL-%d", i+1), Number: i + 1, Title: id, Version: 1,
					Team: d.Teams[0], State: d.States[0], Creator: d.Viewer, CreatedAt: at, UpdatedAt: at}
				if id == "child" {
					parent := "parent"
					issue.ParentID = &parent
				}
				d.Issues = append(d.Issues, issue)
			}
		}
		for i := range count {
			key, link := fmt.Sprintf("link-%03d", i), "other"
			if i == 2 || variant == "sequence-all" || variant == "sequence-63" && i < 63 {
				link = "child"
			}
			if variant == "inline" && i == 1 {
				key = strings.Repeat("k", 192)
			}
			d.SLAEvents = append(d.SLAEvents, domain.SLAEvent{ID: key, IssueID: link, Type: "start"})
			if variant != "family" && variant != "sequence" {
				continue
			}
			d.Asks = append(d.Asks, domain.Ask{ID: key, IssueID: link})
			d.CustomerRequests = append(d.CustomerRequests, domain.CustomerRequest{ID: key, IssueID: link})
			d.Documents = append(d.Documents, domain.Document{ID: key, SlugID: key, IssueID: link, Title: key, Version: 1})
			d.Drafts = append(d.Drafts, domain.Draft{ID: key, ResourceID: link})
			d.Favorites = append(d.Favorites, domain.Favorite{ID: key, ResourceID: link})
			d.IssueSLAs = append(d.IssueSLAs, domain.IssueSLA{ID: key, IssueID: link})
			d.IssueSuggestions = append(d.IssueSuggestions, domain.IssueSuggestion{ID: key, IssueID: link})
			d.ProjectTemplates = append(d.ProjectTemplates, domain.ProjectTemplate{ID: key, IssueIDs: []string{"keep", link}})
			d.Releases = append(d.Releases, domain.Release{ID: key, SlugID: key, IssueIDs: []string{link, "keep"}})
			d.Subscriptions = append(d.Subscriptions, domain.Subscription{ID: key, ResourceID: link})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repo, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repo.releaseMetadataLogicalSources)
	repo.metadataResidency.requireCoverage = true
	if err := repo.ReloadWorkspaceFromSQLForTesting(ctx, ws); err != nil {
		t.Fatal(err)
	}
	return f, repo
}

func deleteHeaderFixture(t *testing.T, variant string) (scaleFixture, *SQLiteStore, *metadataLogicalSource, *metadataLogicalSource) {
	t.Helper()
	count := 6
	if variant == "limit" {
		count = legacyMetadataPointRowsMax + 4
	}
	f, repo := deleteHeaderDatabase(t, variant, count)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	old, err := repo.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(old.Release)
	p := &issueDeleteImage{deleting: map[string]bool{"parent": true, "child": true}}
	owner := &ResourceRead{store: repo}
	defer owner.Close()
	before, err := p.inputs(ctx, owner, old)
	if err != nil {
		t.Fatal(err)
	}
	after := domain.Bootstrap{}
	for _, id := range []string{"parent", "child"} {
		after.Trash = append(after.Trash, domain.TrashEntry{ID: "trash-" + id, ResourceType: "issue", ResourceID: id, DeletedAt: time.Unix(100, 0).UTC()})
	}
	if variant == "family" {
		if len(p.ordinals) != 11 {
			t.Fatalf("selected %d link collections", len(p.ordinals))
		}
		after.CustomerRequests = []domain.CustomerRequest{{}}
		after.Documents = []domain.Document{{}}
		after.ProjectTemplates = []domain.ProjectTemplate{{IssueIDs: []string{"keep"}}}
		after.Releases = []domain.Release{{IssueIDs: []string{"keep"}}}
	} else {
		p.ordinals = nil
	}
	target, err := p.image(ctx, owner, old, before, after)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Release)
	if variant == "family" {
		return f, repo, old, target
	}
	next, err := target.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name != "slaEvents" {
			return metadataAggregateStoredNode{node}, false, nil
		}
		row := issueDeleteCollection{base: node, remove: map[int]bool{}}
		switch variant {
		case "first":
			row.remove[0] = true
		case "last":
			row.remove[count-1] = true
		case "neighbours":
			row.remove[2], row.remove[3] = true, true
		case "one", "all", "limit":
			for i := range count {
				switch variant {
				case "one":
					row.remove[i] = i != 2
				case "all":
					row.remove[i] = true
				case "limit":
					row.remove[i] = i > 2
				}
			}
		case "insert":
			row.prefix = []metadataAggregateNode{legacyMetadataWriteNativeRecord{reflect.ValueOf(domain.SLAEvent{ID: "added"})}}
		case "reorder", "duplicate":
			row.remove[2] = true
			row.remove[4] = variant == "reorder"
			row.remove[3] = variant == "duplicate"
			err := scopedImageVisit(ctx, target, name, func(i int, child metadataLogicalNode) error {
				if i == 4 {
					row.prefix = []metadataAggregateNode{metadataAggregateStoredNode{child}}
				}
				return nil
			})
			if err != nil {
				return nil, false, err
			}
		case "edit", "recoded":
			row.remove[2] = true
			status := "ended"
			if variant == "recoded" {
				// Equal bytes written independently have no shared frame origin.
				status = "start"
			}
			row.fields = map[int]map[string]reflect.Value{3: {"Type": reflect.ValueOf(status)}}
		case "middle", "inline":
			row.remove[2] = true
		default:
			t.Fatal(variant)
		}
		return row, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Release)
	return f, repo, old, next
}

func deleteHeaderContext(ctx context.Context) context.Context {
	p := &issueDeleteImage{}
	ctx = context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, p.extraFields())
	if points, ok := any(p).(scopedImagePointFields); ok {
		ctx = withLegacyMetadataPointFields(ctx, newLegacyMetadataPointRequest(points.pointFields()))
	}
	return ctx
}

func TestIssueDeleteHeaderRows(t *testing.T) {
	f, repo, old, next := deleteHeaderFixture(t, "family")
	ctx := deleteHeaderContext(t.Context())
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	work := &ResourceRead{store: repo}
	defer work.Close()
	plan := legacyMetadataWritePlan{store: repo, workspace: f.data.Workspace.URLKey, baseStamp: old.Stamp(), keyState: old.fenceState.Load(), tx: tx, work: work, requested: next}
	for _, link := range issueDeleteRows {
		field, _ := metadataFieldByName(link.field)
		selected := &legacyMetadataWriteField{field: field, before: old.fields[field.index], next: next.fields[field.index]}
		planned := false
		if slices.Contains(legacyMetadataPointFields(ctx), link.field) {
			planned, err = plan.pointHeaders(ctx, selected)
			if err != nil {
				t.Fatal(err)
			}
		}
		if !planned {
			if err := plan.headers(ctx, selected); err != nil {
				t.Fatal(err)
			}
		}
		want := 1
		if !link.link {
			unproven := plan
			unproven.keyState = nil
			probe := &legacyMetadataWriteField{field: field, before: selected.before, next: selected.next}
			if ok, err := unproven.pointHeaders(ctx, probe); err != nil || ok || len(probe.rows) != 0 {
				t.Fatalf("%s: expected complete headers without stored keys, planned=%t err=%v", link.field, ok, err)
			}
			want = 3
			if len(selected.order) != 2 || selected.rows[selected.order[0]].ordinal != 0 || selected.rows[selected.order[1]].ordinal != 4 {
				t.Errorf("%s: missing first or last survivor", link.field)
			}
		}
		if !planned || len(selected.rows) != want {
			t.Errorf("%s: planned %d rows, want %d point rows", link.field, len(selected.rows), want)
		}
	}
}

type deleteHeaderResult struct {
	rows      map[metadataRecordKey]metadataRecord
	versions  []string
	journal   CommittedChange
	installed map[string]any
	inline    map[string]string
}

func deleteHeaderWrite(t *testing.T, variant string, off bool, plans int64) deleteHeaderResult {
	t.Helper()
	f, repo, old, target := deleteHeaderFixture(t, variant)
	ws := f.data.Workspace.URLKey
	head := scaleHead(t, f)
	prior := legacyMetadataPointPlansOff.Swap(off)
	defer legacyMetadataPointPlansOff.Store(prior)
	ctx := deleteHeaderContext(t.Context())
	repo.writeMu.Lock()
	defer repo.writeMu.Unlock()
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	start := legacyMetadataPointPlans.Load()
	merged, err := repo.persistLegacyMetadataImage(ctx, tx, ws, old, target)
	if err != nil {
		t.Fatal(err)
	}
	defer merged.Release()
	if off {
		plans = 0
	}
	if got := legacyMetadataPointPlans.Load() - start; got != plans {
		t.Fatalf("planned %d point fields, want %d", got, plans)
	}
	candidate, err := metadataLogicalInstalledCandidate(ctx, merged)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := repo.prepareLegacyResidentPublication(ctx, tx, ws, candidate, old.Stamp(), true, true)
	if err != nil {
		candidate.Release()
		t.Fatal(err)
	}
	defer pub.Close()
	if err := tx.commit(pub.Install); err != nil {
		t.Fatal(err)
	}
	return readDeleteHeaders(t, f, repo, head, variant, []string{"trash-parent", "trash-child", "previous"})
}

func readDeleteHeaders(t *testing.T, f scaleFixture, repo *SQLiteStore, head, variant string, wantTrash []string) deleteHeaderResult {
	t.Helper()
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	out := deleteHeaderResult{installed: map[string]any{}, inline: map[string]string{}}
	page := loopStampJournal(t, f.SQLiteStore, f.data.Workspace.ID, head)
	if len(page.Transactions) != 1 {
		t.Fatalf("got %d journal transactions", len(page.Transactions))
	}
	out.journal = page.Transactions[0]
	out.journal.TxID = ""
	// Isolated databases have different journal generations and transaction IDs.
	_, out.journal.AuthzEpoch, _ = strings.Cut(out.journal.AuthzEpoch, ":")
	names := []string{"slaEvents", "trash"}
	if variant == "family" {
		names = (&issueDeleteImage{}).extraFields()
	}
	for _, name := range names {
		value, err := projectLinkInstalledField(t, repo, ws, name)
		if err != nil {
			t.Fatal(err)
		}
		out.installed[name] = value
	}
	trash, ok := out.installed["trash"].([]any)
	if !ok || len(trash) != len(wantTrash) {
		t.Fatalf("installed %d trash entries, want %d", len(trash), len(wantTrash))
	}
	for i, id := range wantTrash {
		if entry, ok := trash[i].(map[string]any); !ok || entry["id"] != id {
			t.Fatalf("expected %s at trash position %d", id, i)
		}
	}
	verify, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer verify.Rollback()
	image := legacyDeltaBudgetImage(t, verify, ws)
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(image.Root), &root); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		out.inline[name] = string(root[name])
	}
	out.rows = image.Rows
	for key := range out.rows {
		if !slices.Contains(names, key.field) {
			delete(out.rows, key)
		}
	}
	rows, err := verify.QueryContext(ctx, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key", ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var field, key string
		var version, deleted int64
		if err := rows.Scan(&field, &key, &version, &deleted); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(names, field) || field == "@core" {
			out.versions = append(out.versions, fmt.Sprintf("%s/%s %d %d", field, key, version, deleted))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func deleteHeaderSequence(t *testing.T, variant string, off, refuse bool) deleteHeaderResult {
	t.Helper()
	count := 6
	if variant == "sequence-63" {
		count = 70
	}
	f, repo := deleteHeaderDatabase(t, variant, count)
	ws, actor := f.data.Workspace.URLKey, f.data.Viewer
	_, token, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	repo.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error { return run() }))
	prior := legacyMetadataPointPlansOff.Swap(off)
	defer legacyMetadataPointPlansOff.Store(prior)
	remove := func(id string, children ...string) {
		t.Helper()
		selection := IssueDeleteSelection{ID: id, Principal: actor.ID}
		ctx := WithIssueRecordMutations(ContextWithActor(t.Context(), actor), id)
		ctx, err := repo.WithIssueDeleteSession(ctx, ws, f.data.Workspace.ID, token, selection, allowProjectFixtureMethod)
		if err != nil {
			t.Fatal(err)
		}
		owner := &ResourceRead{store: repo}
		defer owner.Close()
		calls, reads := 0, 0
		locked := false
		denied := false
		budget := repo.metadataResidency.work
		preflight := "SELECT " + owner.byteLength("w.data") + " FROM workspace_states w WHERE w.workspace_key=?"
		ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			locked = locked || q == "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE"
			if refuse && len(children) > 0 && calls == 1 && q == preflight && !denied {
				// Leave one byte less than the key payload alone, then restore
				// the normal allowance for the complete plan.
				budget.mu.Lock()
				limit, prior := budget.limit, budget.observeAdmission
				budget.limit = budget.used + 7*count*191 - 1
				observe := func(_ context.Context, bytes int, refused bool) {
					budget.limit, budget.observeAdmission = limit, prior
					denied = refused && bytes >= 7*count*191
				}
				budget.observeAdmission = &observe
				budget.mu.Unlock()
			}
			if strings.HasPrefix(q, "SELECT r.field,r.record_key,r.collection_order,") {
				reads++
				want := []any{ws, "asks", "drafts", "favorites", "issueSlas", "issueSuggestions", "slaEvents", "subscriptions"}
				if locked || !slices.Equal(args, want) {
					t.Errorf("expected only removal keys before the epoch lock, locked=%t fields=%v", locked, args)
				}
			}
		})
		err = repo.DeleteIssueScoped(owner.metadataOutputContext(ctx), ws, selection, map[string]string{"id": id},
			func(d domain.Bootstrap, _ domain.Issue) bool { return d.ViewerRole == "owner" },
			func(d *domain.Bootstrap, family []string) error {
				calls++
				if !slices.Equal(family, children) || len(d.Issues) != 1+len(children) {
					return fmt.Errorf("unexpected family for %s: %v", id, family)
				}
				for _, key := range append([]string{id}, family...) {
					d.Trash = append(d.Trash, domain.TrashEntry{ID: "trash-" + key, ResourceType: "issue", ResourceID: key, DeletedAt: time.Unix(100, 0).UTC()})
				}
				d.Issues = nil
				if len(family) != 0 {
					d.Asks, d.Drafts, d.Favorites, d.Subscriptions = nil, nil, nil, nil
					d.IssueSLAs, d.IssueSuggestions, d.SLAEvents = nil, nil, nil
					if variant == "sequence" {
						d.CustomerRequests[0].IssueID, d.Documents[0].IssueID = "", ""
						d.ProjectTemplates[0].IssueIDs, d.Releases[0].IssueIDs = []string{"keep"}, []string{"keep"}
					}
				}
				return nil
			})
		if err != nil || calls != 1 {
			t.Fatalf("delete %s: callbacks=%d err=%v", id, calls, err)
		}
		wantReads := 0
		if !off && !refuse && variant == "sequence" && len(children) > 0 {
			wantReads = 1
		}
		if denied != (refuse && len(children) > 0) {
			t.Errorf("delete %s: unexpected key budget refusal=%t", id, denied)
		}
		if reads != wantReads {
			t.Errorf("delete %s: read stored keys %d times, want %d", id, reads, wantReads)
		}
	}
	remove("plain1")
	remove("plain2")
	head, start := scaleHead(t, f), legacyMetadataPointPlans.Load()
	remove("parent", "child")
	if used := repo.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("deletion retained %d bytes", used)
	}
	want := int64(11)
	if off || variant != "sequence" {
		want = 0
	} else if refuse {
		want = 4 // In-place edits need no stored keys.
	}
	if got := legacyMetadataPointPlans.Load() - start; got != want {
		t.Errorf("planned %d point fields after two plain deletions, want %d", got, want)
	}
	return readDeleteHeaders(t, f, repo, head, "family", []string{"trash-parent", "trash-child", "trash-plain2", "trash-plain1", "previous"})
}

func TestIssueDeleteHeaderSequence(t *testing.T) {
	for _, variant := range []string{"sequence", "sequence-63", "sequence-all"} {
		t.Run(variant, func(t *testing.T) {
			complete := deleteHeaderSequence(t, variant, true, false)
			point := deleteHeaderSequence(t, variant, false, false)
			if !reflect.DeepEqual(complete, point) {
				t.Error("family rows, order, versions, journal or installed image differ after two plain deletions")
			}
			if variant == "sequence" && !reflect.DeepEqual(complete, deleteHeaderSequence(t, variant, false, true)) {
				t.Error("family deletion differs after key budget refusal")
			}
		})
	}
}

func TestIssueDeleteHeaderDifferential(t *testing.T) {
	for _, test := range []struct {
		name  string
		plans int64
	}{
		{"family", 11}, {"first", 1}, {"middle", 1}, {"last", 1}, {"neighbours", 1}, {"one", 1},
		{"all", 0}, {"edit", 0}, {"recoded", 0}, {"reorder", 0}, {"insert", 0}, {"duplicate", 0}, {"inline", 0}, {"limit", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			complete := deleteHeaderWrite(t, test.name, true, 0)
			point := deleteHeaderWrite(t, test.name, false, test.plans)
			if !reflect.DeepEqual(complete.rows, point.rows) || !reflect.DeepEqual(complete.inline, point.inline) {
				t.Error("stored data or collection order differs")
			}
			if !reflect.DeepEqual(complete.versions, point.versions) {
				t.Errorf("record versions differ: %v vs %v", complete.versions, point.versions)
			}
			if !reflect.DeepEqual(complete.journal, point.journal) {
				t.Errorf("journal differs: %v vs %v", complete.journal, point.journal)
			}
			if !reflect.DeepEqual(complete.installed, point.installed) {
				t.Error("installed image differs")
			}
		})
	}
}

// Commit the peer after the family writer retains its source but before it
// reads the base revision. The next attempt must keep the edited survivor.
func TestIssueDeleteHeaderPeer(t *testing.T) {
	for _, off := range []bool{true, false} {
		t.Run(fmt.Sprintf("off=%t", off), func(t *testing.T) {
			prior := legacyMetadataPointPlansOff.Swap(off)
			defer legacyMetadataPointPlansOff.Store(prior)
			f := newLinkedIssueDeleteFixture(t)
			ws := f.data.Workspace.URLKey
			if err := f.store.MutateWorkspace(WithColdWork(t.Context(), "surviving links"), ws, "test.links", "", nil, func(d *domain.Bootstrap) error {
				for _, id := range []string{"first", "peer", "last"} {
					d.SLAEvents = append(d.SLAEvents, domain.SLAEvent{ID: id, IssueID: "other", Type: "start"})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := f.coordinated
			edited := false
			ctx := WithSQLStatementObserver(f.ctx, func(q string) {
				if edited || f.coordinated-before != 2 || !strings.HasPrefix(q, "SELECT "+metadataStampColumns) {
					return
				}
				edited = true
				peer, err := f.store.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Rollback()
				raw, err := json.Marshal(domain.SLAEvent{ID: "peer", IssueID: "other", Type: "ended"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = peer.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='slaEvents' AND record_key='peer'", raw, ws); err != nil {
					t.Fatal(err)
				}
				if err = peer.Commit(); err != nil {
					t.Fatal(err)
				}
			})
			start := legacyMetadataPointPlans.Load()
			if err := f.remove(ctx, func(d *domain.Bootstrap) error {
				if !edited || len(d.SLAEvents) != 1 || d.SLAEvents[0].IssueID != f.selection.ID {
					return fmt.Errorf("unexpected deletion selection")
				}
				d.SLAEvents = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.check(t, 1, 1)
			if (legacyMetadataPointPlans.Load() > start) == off {
				t.Fatal("unexpected planning path")
			}
			installed, err := projectLinkInstalledField(t, f.store, ws, "slaEvents")
			if err != nil {
				t.Fatal(err)
			}
			raw := inlineWriterField(t, f.store, ws, "slaEvents")
			var stored any
			if err := json.Unmarshal(raw, &stored); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(installed, stored) {
				t.Fatal("installed links differ from SQL")
			}
			var events []domain.SLAEvent
			if err := json.Unmarshal(raw, &events); err != nil || len(events) != 3 || events[1].ID != "peer" || events[1].Type != "ended" {
				t.Fatalf("surviving links: %v %v", events, err)
			}
		})
	}
}
