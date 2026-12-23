package store

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectScopedSummaryPreservesFallbackHistory(t *testing.T) {
	for _, mode := range []string{"over-page", "description-omitted"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			p := documentPointStoredProject(t, f, summaryProjectID)
			if mode == "over-page" {
				p.Description = strings.Repeat("x", MetadataRecordPageMaxBytes)
			} else {
				p.Description = ""
				p.DescriptionOmitted = true
			}
			p.ProgressHistory = []domain.ProjectProgressHistoryPoint{
				{Date: p.CreatedAt, Value: math.Copysign(0, -1)},
			}
			// The typed encoder would omit both of these legacy history fields.
			raw, err := json.Marshal(struct {
				domain.Project
				Scope     []domain.ProjectProgressHistoryPoint `json:"scopeHistory"`
				Completed []domain.ProjectProgressHistoryPoint `json:"completedScopeHistory"`
				Future    json.RawMessage                      `json:"futureMetadata"`
			}{p, []domain.ProjectProgressHistoryPoint{}, nil, json.RawMessage(`{"wide":9007199254740993,"summary":"keep"}`)})
			if err != nil {
				t.Fatal(err)
			}
			if (len(raw) > MetadataRecordPageMaxBytes) != (mode == "over-page") {
				t.Fatalf("unexpected fixture size %d", len(raw))
			}
			const row = " WHERE workspace_key=? AND field='projects' AND record_key=?"
			if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=?"+row, raw, ws, p.ID); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			read := func() map[string]json.RawMessage {
				t.Helper()
				var data []byte
				if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records"+row, ws, p.ID).Scan(&data); err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				return fields
			}
			before := read()
			if string(before["scopeHistory"]) != "[]" || string(before["completedScopeHistory"]) != "null" || !bytes.Contains(before["progressHistory"], []byte(`"value":-0`)) || before["futureMetadata"] == nil {
				t.Fatal("missing history or extension in fixture")
			}

			// Exercise the whole scoped write, including any fallback after preparation.
			var calls int
			ctx := summaryEditContext(t.Context(), f.data.Viewer)
			if err := editSummary(ctx, view, ws, "new summary", func(*domain.Bootstrap) error {
				calls++
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			after := read()
			if calls != 1 || string(after["summary"]) != `"new summary"` {
				t.Fatalf("callbacks=%d summary=%s", calls, after["summary"])
			}
			for _, field := range []string{"scopeHistory", "completedScopeHistory", "progressHistory", "futureMetadata", "description", "descriptionOmitted"} {
				if !bytes.Equal(before[field], after[field]) {
					t.Errorf("%s changed from %.100s to %.100s", field, before[field], after[field])
				}
			}
		})
	}
}
