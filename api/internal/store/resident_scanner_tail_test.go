package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestResidentScannerTail(t *testing.T) {
	for _, tc := range []struct {
		rows, size, headers int
	}{{0, 1, 1}, {31, 1, 1}, {32, 1, 2}, {33, 1, 2}, {3, MetadataRecordPageMaxBytes / 2, 3}} {
		t.Run(fmt.Sprint(tc.rows), func(t *testing.T) {
			f, view, tx := residentScannerFixture(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			raw := []byte(`"` + strings.Repeat("x", tc.size) + `"`)
			for i := range tc.rows {
				_, err := tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'teams',?,?,?)", ws, fmt.Sprintf("t-%03d", i), i, raw)
				if err != nil {
					t.Fatal(err)
				}
			}
			// The fixture writes the test rows before scanning. Model the
			// immutable read phase of a network snapshot from here on.
			tx.repeatableRead = true
			for pass := range 2 {
				headers := 0
				observe := WithSQLStatementObserver(ctx, func(q string) {
					if strings.HasPrefix(q, "SELECT record_key,collection_order,") && !strings.Contains(q, "CASE WHEN") {
						headers++
					}
				})
				seen := 0
				err := view.scanResidentMetadataField(observe, tx, ws, "teams", copyStamp{}, func(page []metadataCacheRow) error {
					for _, row := range page {
						if row.Key != fmt.Sprintf("t-%03d", seen) || string(row.Data) != string(raw) {
							t.Fatalf("row %d returned key %q or changed data", seen, row.Key)
						}
						seen++
					}
					return nil
				})
				if err != nil || seen != tc.rows || headers != tc.headers {
					t.Fatalf("pass %d rows=%d header queries=%d want=%d err=%v", pass, seen, headers, tc.headers, err)
				}
			}
			if tc.rows == 31 {
				wait, cancel := context.WithCancel(ctx)
				defer cancel()
				err := view.scanResidentMetadataField(wait, tx, ws, "teams", copyStamp{}, func([]metadataCacheRow) error {
					cancel()
					return nil
				})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("last visitor cancellation: %v", err)
				}
			}
		})
	}
}

func TestResidentScannerMovingReader(t *testing.T) {
	f, view, tx := residentScannerFixture(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	add := func(key string) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'teams',?,1,?)", ws, key, []byte("null")); err != nil {
			t.Fatal(err)
		}
	}
	add("first")
	r := &residentScannerReader{tx: tx}
	seen := 0
	err := view.scanResidentMetadataField(ctx, r, ws, "teams", copyStamp{}, func(rows []metadataCacheRow) error {
		seen += len(rows)
		if seen == 1 {
			add("second")
		}
		return nil
	})
	if err != nil || seen != 2 {
		t.Fatalf("moving reader visited %d rows: %v", seen, err)
	}
	if len(view.metadataResidency.cache) != 0 {
		t.Fatal("moving reader cached rows without a fixed snapshot")
	}
}
