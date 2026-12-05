package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestSelectedCallbackPersistsDeclaredFieldsAndResponse(t *testing.T) {
	f := servingJournalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "selected mutation fixture")
	workspace := f.data.Workspace
	if err := f.MutateWorkspace(ctx, workspace.URLKey, "test.callback_seed", "p04-guard", nil, func(data *domain.Bootstrap) error {
		if data.Settings == nil {
			data.Settings = map[string]any{}
		}
		data.Settings["p04Required"] = "required value"
		data.Settings["required"] = "response metadata"
		data.Documents = append(data.Documents, domain.Document{ID: "p04-existing", Title: "Keep this document"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx = WithMetadataFields(ctx, "settings")
	var response string
	calls := 0
	if err := f.MutateWorkspace(ctx, workspace.URLKey, "pulse.summary_scheduled", "p04-guard", nil, func(data *domain.Bootstrap) error {
		calls++
		response, _ = data.Settings["required"].(string)
		data.Settings["result"] = data.Settings["p04Required"]
		if len(data.Documents) != 0 {
			t.Fatal("settings callback received an unrelated document")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if response != "response metadata" || calls != 1 {
		t.Fatalf("callback response = %q in %d calls", response, calls)
	}
	before := scaleHead(t, f)
	denied := errors.New("reject callback output")
	if err := f.MutateWorkspace(ctx, workspace.URLKey, "pulse.summary_scheduled", "p04-guard", nil, func(data *domain.Bootstrap) error {
		data.Settings["result"] = "must not persist"
		data.Documents = append(data.Documents, domain.Document{ID: "p04-new"})
		return denied
	}); !errors.Is(err, denied) {
		t.Fatalf("failed callback = %v", err)
	}
	if after := scaleHead(t, f); after != before {
		t.Fatalf("failed callback changed journal head from %q to %q", before, after)
	}
	check := func(data domain.Bootstrap) {
		t.Helper()
		if data.Settings["result"] != "required value" || len(data.Documents) != 1 || data.Documents[0].ID != "p04-existing" || data.Documents[0].Title != "Keep this document" {
			t.Fatalf("mutation settings=%v documents=%v", data.Settings, data.Documents)
		}
	}
	check(storedState(t, f.SQLiteStore, workspace.URLKey))
	if err := f.ReloadWorkspace(t.Context(), workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	data, found, err := f.WorkspaceMetadataScoped(t.Context(), workspace.URLKey, MetadataRecordScope{Fields: []string{"settings", "documents"}})
	if err != nil || !found {
		t.Fatalf("reload settings and documents: %v", err)
	}
	check(data)
}
