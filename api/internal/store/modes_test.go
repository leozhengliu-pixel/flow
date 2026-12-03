package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestScaleUnreadyJournalPreservesLegacyRecords(t *testing.T) {
	for _, schema := range []string{"absent", "disabled"} {
		t.Run(schema, func(t *testing.T) {
			var legacyJSON []byte
			var legacySQL []string
			for _, mode := range []string{"off", "", "shadow", "on"} {
				t.Run(fmt.Sprintf("mode-%q", mode), func(t *testing.T) {
					t.Setenv("FLOW_RECORD_JOURNAL", "off")
					var s *SQLiteStore
					var workspace string
					if schema == "absent" {
						s, workspace = catalogScaleDatabase(t)
					} else {
						f := journalScaleDatabase(t)
						s, workspace = f.SQLiteStore, f.data.Workspace.URLKey
					}
					t.Setenv("FLOW_RECORD_JOURNAL", mode)
					if s.db.journalReady.Load() {
						t.Fatal("fixture unexpectedly has a ready journal")
					}
					var statements []string
					ctx := WithSQLStatementObserver(t.Context(), func(query string) { statements = append(statements, query) })
					key := RecordKey{"projects", "unready-project"}
					raw := []byte(`{"id":"unready-project","name":"Legacy project","description":"Canonical body"}`)
					if _, err := s.db.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,0,?)`, workspace, key.Kind, key.ID, raw); err != nil {
						t.Fatal(err)
					}
					for pass := 0; ; pass++ {
						progress, err := s.BackfillMetadataCatalog(ctx, workspace, key.Kind)
						if err != nil || pass >= 5 {
							t.Fatalf("catalog backfill: pass=%d err=%v", pass, err)
						}
						if progress.Complete {
							break
						}
					}
					detail, err := s.ReadCanonicalRecords(ctx, workspace, []RecordKey{key, {Kind: key.Kind, ID: "missing"}}, "detail")
					if err != nil || len(detail.Items) != 2 || detail.Items[0].Version != metadataFingerprint(raw) || !bytes.Equal(detail.Items[0].Data, raw) || !detail.Items[1].Missing {
						t.Fatalf("canonical detail: %+v err=%v", detail, err)
					}
					summary, err := s.ReadCanonicalRecords(ctx, workspace, []RecordKey{key}, "summary")
					if err != nil {
						t.Fatal(err)
					}
					canonical, err := s.ReadCanonicalRecordPage(ctx, workspace, PageRequest{Kind: key.Kind})
					if err != nil {
						t.Fatal(err)
					}
					catalog, err := s.ReadMetadataCatalogPage(ctx, workspace, PageRequest{Kind: key.Kind})
					if err != nil || len(catalog.Items) != 1 || catalog.Items[0].Version != metadataFingerprint(raw) {
						t.Fatalf("catalog page: %+v err=%v", catalog, err)
					}
					version, err := s.RealtimeMetadataVersion(ctx, workspace, key)
					if err != nil || version != metadataFingerprint(raw) {
						t.Fatalf("realtime version: %s err=%v", version, err)
					}
					encoded, err := json.Marshal([]any{detail, summary, canonical, catalog, version})
					if err != nil {
						t.Fatal(err)
					}
					if mode == "off" {
						legacyJSON, legacySQL = encoded, statements
					} else if !bytes.Equal(encoded, legacyJSON) || !slices.Equal(statements, legacySQL) {
						t.Fatalf("unready journal changed legacy JSON or SQL in mode %q", mode)
					}
				})
			}
		})
	}
}

func TestScaleCatalogExplainIndexesModes(t *testing.T) {
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	t.Cleanup(func() {
		for _, table := range []string{"metadata_catalog_relations", "metadata_catalog"} {
			if _, err := f.db.ExecContext(context.Background(), `DELETE FROM `+table+` WHERE workspace_key=?`, f.data.Workspace.URLKey); err != nil {
				t.Error(err)
			}
		}
	})
	scaleCatalogExplainIndexes(t, f.SQLiteStore, f.data.Workspace.URLKey, true)
}

func TestScaleCatalogCursorOrder(t *testing.T) {
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 7 {
		id := fmt.Sprintf("cursor-project-%d", i)
		raw, err := json.Marshal(map[string]any{"id": id, "name": id, "createdAt": base.Add(time.Duration(i/2) * time.Second), "updatedAt": base.Add(time.Duration((6-i)/2) * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		if err := writeMetadataRecordRow(t.Context(), tx, workspace, metadataRecordKey{"projects", id}, metadataRecord{data: raw, order: i / 2}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	scaleFinish(t, f.SQLiteStore, workspace, "projects")
	for _, tc := range []struct {
		order string
		ids   []int
	}{
		{"collection", []int{0, 1, 2, 3, 4, 5, 6}},
		{"createdAt", []int{6, 5, 4, 3, 2, 1, 0}},
		{"updatedAt", []int{0, 2, 1, 4, 3, 6, 5}},
	} {
		t.Run(tc.order, func(t *testing.T) {
			q := PageRequest{Kind: "projects", Order: tc.order, Limit: 2}
			for start := 0; start < len(tc.ids); start += q.Limit {
				ids := tc.ids[start:min(start+q.Limit, len(tc.ids))]
				page, err := f.ReadMetadataCatalogPage(t.Context(), workspace, q)
				if err != nil || len(page.Items) != len(ids) {
					t.Fatalf("page starting at %d after %q: items=%d err=%v", start, q.Cursor, len(page.Items), err)
				}
				for i, id := range ids {
					if want := fmt.Sprintf("cursor-project-%d", id); page.Items[i].Key.ID != want {
						t.Fatalf("item %d = %q, want %q", start+i, page.Items[i].Key.ID, want)
					}
				}
				more := start+len(ids) < len(tc.ids)
				if page.HasMore != more || (page.Next != "") != more || more && page.Next == q.Cursor {
					t.Fatalf("invalid continuation after item %d: more=%t next=%q", start+len(ids)-1, page.HasMore, page.Next)
				}
				q.Cursor = page.Next
			}
		})
	}
}
