package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestScaleDocumentDeleteRestorePreservesOtherRecords(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	repo, _ := scaleOwnedStore(t)
	initial := repo.Bootstrap()
	key := initial.Workspace.URLKey
	ctx := WithMutationScope(ContextWithActor(t.Context(), initial.Viewer), MutationScope{Resources: []string{"p17-target"}})
	previous := domain.TrashEntry{ID: "p17-previous", ResourceType: "document", Payload: json.RawMessage(`{"id":"p17-deleted","content":"preserved trash"}`)}
	if err := repo.MutateWorkspace(t.Context(), key, "p17.fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = []domain.Document{{ID: "p17-other", Content: strings.Repeat("other body", 8192), ContentData: map[string]any{"nested": []any{"preserved"}}}, {ID: "p17-target", Content: "target", Creator: data.Viewer}, {ID: "p17-last", Content: "last"}}
		data.Trash = []domain.TrashEntry{previous}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	stored, _ := repo.WorkspaceMetadata(key)
	if err := repo.MutateWorkspace(ctx, key, "document.deleted", "p17-target", nil, func(data *domain.Bootstrap) error {
		if len(data.Documents) != 3 || data.Documents[1].ID != "p17-target" {
			t.Fatal("delete callback lost the target or collection order")
		}
		raw, err := json.Marshal(data.Documents[1])
		if err != nil {
			return err
		}
		data.Trash = append([]domain.TrashEntry{{ID: "p17-new", ResourceType: "document", ResourceID: "p17-target", Payload: raw}}, data.Trash...)
		data.Documents = slices.Delete(data.Documents, 1, 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func(documents []domain.Document, trashIDs []string) {
		t.Helper()
		if err := repo.ReloadWorkspace(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		after, _ := repo.WorkspaceMetadata(key)
		var ids []string
		for _, entry := range after.Trash {
			ids = append(ids, entry.ID)
		}
		want, _ := json.Marshal(documents)
		got, _ := json.Marshal(after.Documents)
		if string(want) != string(got) || !slices.Equal(ids, trashIDs) || !reflect.DeepEqual(stored.Trash[0], after.Trash[len(after.Trash)-1]) {
			t.Fatalf("document/trash mutation changed an unrelated record or collection order: trash=%v", ids)
		}
	}
	check([]domain.Document{stored.Documents[0], stored.Documents[2]}, []string{"p17-new", "p17-previous"})
	if err := repo.MutateWorkspace(ctx, key, "trash.restored", "p17-new", nil, func(data *domain.Bootstrap) error {
		var restored domain.Document
		if err := json.Unmarshal(data.Trash[0].Payload, &restored); err != nil {
			return err
		}
		data.Documents = append([]domain.Document{restored}, data.Documents...)
		data.Trash = data.Trash[1:]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check([]domain.Document{stored.Documents[1], stored.Documents[0], stored.Documents[2]}, []string{"p17-previous"})
}

func TestScaleDocumentMutationRefreshesReferencesBeforeActor(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	repo, _ := scaleOwnedStore(t)
	initial := repo.Bootstrap()
	key := initial.Workspace.URLKey
	stored, request, stale := initial.Viewer, initial.Viewer, initial.Viewer
	stored.Name, request.Name, stale.Name = "Stored actor", "Request actor", "Previous"
	if err := repo.MutateWorkspace(t.Context(), key, "p17.fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Users = []domain.User{stored}
		data.Projects = []domain.Project{{ID: "unrelated", Creator: &stale}}
		data.Documents = []domain.Document{{ID: "target", Title: "Before"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx := WithMutationScope(ContextWithActor(t.Context(), request), MutationScope{Resources: []string{"target"}})
	if err := repo.MutateWorkspace(ctx, key, "document.updated", "target", nil, func(data *domain.Bootstrap) error {
		if data.Projects[0].Creator.Name != stored.Name || data.Users[0].Name != request.Name {
			t.Fatal("reference refresh used the stale project author or the request actor")
		}
		data.Documents[0].Title = "After"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	after, _ := repo.WorkspaceMetadata(key)
	if len(after.Documents) != 1 || after.Documents[0].Title != "After" {
		t.Fatal("canonical callback did not commit the document edit")
	}
	duplicate := domain.Bootstrap{Users: []domain.User{stored}, Documents: []domain.Document{{ID: "target"}, {ID: "target"}}}
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "documents", ID: "target"}}}
	if err := validateMetadataRecordSelection(duplicate, scope); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("ambiguous point record: %v", err)
	}
}

func TestScaleDirectoryBodyGrowthDoesNotIncreaseAllocations(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	repo, _ := scaleOwnedStore(t)
	initial := repo.Bootstrap()
	key := initial.Workspace.URLKey
	measure := func(size int) uint64 {
		if err := repo.MutateWorkspace(t.Context(), key, "p17.fixture", "", nil, func(data *domain.Bootstrap) error {
			data.Documents = []domain.Document{{ID: "p17-directory", Creator: data.Viewer, Content: strings.Repeat("x", size), ContentState: strings.Repeat("y", size), ContentData: map[string]any{"body": strings.Repeat("z", size)}, Revisions: []domain.DocumentRevision{{ID: "history", Content: strings.Repeat("h", size)}}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadWorkspace(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		defer view.releaseMetadataLogicalSources()
		read := func() {
			directory, err := view.BeginDocumentDirectoryRead(t.Context(), key, "", nil)
			if err != nil {
				t.Fatalf("directory: %v", err)
			}
			defer directory.Close()
			if len(directory.Entries) != 1 {
				t.Fatalf("directory returned %d entries, want 1", len(directory.Entries))
			}
			header := directory.Entries[0].Document
			if header.ID != "p17-directory" || header.Content != "" || header.ContentState != "" || header.ContentData != nil || header.Revisions != nil {
				t.Fatal("directory fetched a body/history")
			}
		}
		read()
		directory, err := view.BeginDocumentDirectoryRead(t.Context(), key, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer directory.Close()
		detail, err := directory.Load(t.Context(), directory.Entries[0].Ordinal)
		if err != nil {
			t.Fatal(err)
		}
		if doc := detail.Document; len(doc.Content) != size || len(doc.Revisions) != 1 || len(doc.Revisions[0].Content) != size {
			t.Fatal("loaded detail lost a legal body/history")
		}
		detail.Close()
		if _, err := directory.Load(t.Context(), len(directory.Entries)); !errors.Is(err, ErrMetadataRecordQuery) {
			t.Fatalf("undeclared directory record: %v", err)
		}
		directory.Close()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range 10 {
			read()
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / 10
	}
	small, large := measure(16<<10), measure(160<<10)
	t.Logf("directory bytes/op: body1x=%d body10x=%d", small, large)
	if large > small+(64<<10) {
		t.Fatal("directory allocations grew with body/history size")
	}
}

func TestScaleDifferentialOracleChecksSideEffects(t *testing.T) {
	before := domain.Bootstrap{Documents: []domain.Document{{ID: "target"}, {ID: "hidden"}}, Subscriptions: []domain.Subscription{{ID: "subscription", ResourceID: "target"}}}
	full := cloneCallbackInput(before)
	narrow := cloneCallbackInput(before)
	narrow.Documents = slices.Clone(narrow.Documents[:1])
	callback := func(data *domain.Bootstrap) (string, error) {
		data.Subscriptions[0].Events = []string{strings.Repeat("x", len(data.Documents))}
		return "target", nil
	}
	a, _, _ := runVerifiedCallback(&narrow, nil, nil, nil, callback)
	b, _, _ := runVerifiedCallback(&full, nil, nil, nil, callback)
	a.Data.Documents = b.Data.Documents
	protected, _ := json.Marshal(before)
	if path := compareMutationCallbacks(t.Context(), a, b, protected); !strings.Contains(path, "subscriptions") {
		t.Fatalf("oracle missed an association side effect: %s", path)
	}
	a.Data.Subscriptions = b.Data.Subscriptions
	if path := compareMutationCallbacks(t.Context(), a, b, protected); path != "" || !reflect.DeepEqual(a.Data, b.Data) {
		t.Fatalf("oracle rejected equivalent data: %s", path)
	}
}

func TestScaleCanonicalReadDoesNotDecodeOtherPayloads(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	repo, _ := scaleOwnedStore(t)
	initial := repo.Bootstrap()
	key := initial.Workspace.URLKey
	if err := repo.MutateWorkspace(t.Context(), key, "p17.fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = []domain.Document{{ID: "target", Content: "complete target", Creator: data.Viewer}, {ID: "unrelated", Content: "other document", Creator: data.Viewer}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='documents' AND record_key='unrelated'`, []byte(`{"id":"unrelated","content":{"invalid":"document body"}}`), key); err != nil {
		t.Fatal(err)
	}
	data, err := repo.SelectedDocumentMetadata(t.Context(), key, "", nil, []string{"documents"}, func(domain.Bootstrap) (MetadataRecordScope, bool) {
		return MetadataRecordScope{Read: []RecordKey{{Kind: "documents", ID: "target"}}}, true
	})
	if err != nil || len(data.Documents) != 1 || data.Documents[0].Content != "complete target" {
		t.Fatalf("target canonical read decoded an unrelated payload: %v", err)
	}
}

func TestLegacyRecordSelectionSnapshotAuthorization(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx, workspace, principal := t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID
	at := time.Now().UTC()
	doc := domain.Document{ID: "selected-document", SlugID: "original-ref", Title: "Original", Content: "Selected body", Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
	if err := f.MutateWorkspace(ctx, workspace, "document.created", doc.ID, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, doc)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		stale       bool
		churn       bool
		policyWrite bool
	}{
		{name: "installed revision churn", churn: true},
		{name: "stale reference", stale: true},
		{name: "stale reference and revision churn", stale: true, churn: true},
		{name: "policy change after projection", policyWrite: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := f.ReloadWorkspace(ctx, workspace); err != nil {
				t.Fatal(err)
			}
			stamp, epoch, err := f.accessStampAndEpoch(ctx, workspace)
			if err != nil || epoch == "" {
				t.Fatalf("read fixture authority: epoch=%q err=%v", epoch, err)
			}
			if test.stale {
				doc.SlugID += "-updated"
				doc.Title = "Updated " + doc.Title
				raw, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='documents' AND record_key=?`, raw, workspace, doc.ID); err != nil {
					t.Fatal(err)
				}
				current, currentEpoch, err := f.accessStampAndEpoch(ctx, workspace)
				if err != nil || current == stamp || currentEpoch != epoch {
					t.Fatalf("reference update did not change only the revision: %v -> %v, epoch %q -> %q, err=%v", stamp, current, epoch, currentEpoch, err)
				}
			}
			membersRead, changed := false, false
			checks := 0
			readCtx := WithSQLStatementObserver(t.Context(), func(query string) {
				if !test.churn && !test.policyWrite {
					return
				}
				if strings.HasPrefix(query, workspaceMembersSQL+` ORDER BY`) {
					membersRead = true
				}
				if !membersRead || !strings.HasPrefix(query, "SELECT "+metadataStampColumns) {
					return
				}
				checks++
				if checks != 2 {
					return
				}
				changed = true
				if test.policyWrite {
					if err := f.MutateWorkspace(WithMetadataFields(ctx, "teams"), workspace, "team.updated", "", nil, func(data *domain.Bootstrap) error {
						data.Teams[0].Private = true
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				} else if _, err := f.db.ExecContext(ctx, `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=?`, workspace, cacheKindMetadata); err != nil {
					t.Fatal(err)
				}
			})
			read, err := f.BeginDocumentRead(readCtx, workspace, principal, nil, DocumentReadRequest{Ref: doc.SlugID})
			defer read.Close()
			current, currentEpoch, checkErr := f.accessStampAndEpoch(ctx, workspace)
			write := test.churn || test.policyWrite
			if checkErr != nil || changed != write || (current != stamp) != (test.stale || write) || (currentEpoch != epoch) != test.policyWrite {
				t.Fatalf("write did not interleave as planned: %t, stamp %v -> %v, epoch %q -> %q, err=%v", changed, stamp, current, epoch, currentEpoch, checkErr)
			}
			if test.policyWrite {
				if !errors.Is(err, ErrAuthForbidden) || !errors.Is(err, ErrResourceAccessChanged) || len(read.Data.Documents) != 0 {
					t.Fatalf("document returned after a policy change: %v", err)
				}
				return
			}
			if err != nil || len(read.Data.Documents) != 1 || read.Data.Documents[0].Title != doc.Title || read.Data.Documents[0].Content != doc.Content {
				t.Fatalf("document selection after revision churn: count=%d, want title %q, err=%v", len(read.Data.Documents), doc.Title, err)
			}
		})
	}
}

func TestLegacySelectionsFromInlineSnapshot(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx, workspace, principal := t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID
	doc := domain.Document{ID: "inline-selection", SlugID: "inline-selection-slug", Title: "Inline document", Content: "Inline body", Creator: f.data.Viewer}
	var raw []byte
	if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	var collections map[string]string
	if err := json.Unmarshal(root[metadataCollectionsKey], &collections); err != nil {
		t.Fatal(err)
	}
	delete(collections, "documents")
	root[metadataCollectionsKey], _ = json.Marshal(collections)
	root["documents"], _ = json.Marshal([]domain.Document{doc})
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, workspace); err != nil {
		t.Fatal(err)
	}
	read, err := f.BeginDocumentRead(ctx, workspace, principal, nil, DocumentReadRequest{Ref: doc.SlugID})
	defer read.Close()
	if err != nil || len(read.Data.Documents) != 1 || read.Data.Documents[0].Content != doc.Content {
		t.Fatalf("inline document was not selected from SQL: %v", err)
	}
	window, _, err := f.ResourceWindowMetadata(ctx, workspace, principal, nil, "documents")
	if err != nil || len(window.Documents) != 1 || window.Documents[0].ID != doc.ID || window.Documents[0].Content != "" {
		t.Fatalf("inline window did not return the document header: count=%d, err=%v", len(window.Documents), err)
	}
}
