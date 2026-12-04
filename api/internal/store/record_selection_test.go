package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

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
	data, err := repo.SelectedDocumentMetadata(t.Context(), key, "", nil, func(domain.Bootstrap) (MetadataRecordScope, bool) {
		return MetadataRecordScope{Read: []RecordKey{{Kind: "documents", ID: "target"}}}, true
	})
	if err != nil || len(data.Documents) != 1 || data.Documents[0].Content != "complete target" {
		t.Fatalf("target canonical read decoded an unrelated payload: %v", err)
	}
}
