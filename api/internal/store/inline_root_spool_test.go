package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

func inlineRootSpoolFixture(t *testing.T, raw string) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	view, err := f.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	workspace := f.data.Workspace.URLKey
	var saved []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_states WHERE workspace_key=?", workspace).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.Background(), "UPDATE workspace_states SET data=? WHERE workspace_key=?", saved, workspace); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(view.releaseMetadataLogicalSources)
	return f, view, putInlineRootFixture(t, f, raw)
}

func putInlineRootFixture(t *testing.T, f scaleFixture, raw string) string {
	t.Helper()
	// The PostgreSQL journal trigger parses the bytea root as jsonb.
	if f.dialect == "postgres" {
		raw = string(StripJSONNUL([]byte(raw)))
	}
	workspace := f.data.Workspace.URLKey
	if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_states SET data=? WHERE workspace_key=?", []byte(raw), workspace); err != nil {
		t.Fatal(err)
	}
	var storedBytes int
	if err := f.db.QueryRowContext(t.Context(), "SELECT LENGTH(data) FROM workspace_states WHERE workspace_key=?", workspace).Scan(&storedBytes); err != nil {
		t.Fatal(err)
	}
	if storedBytes != len(raw) {
		t.Fatalf("fixture stored %d bytes, want %d", storedBytes, len(raw))
	}
	return raw
}

func inlineRootSpoolRootQuery(query string) bool {
	value := strings.ToLower(strings.TrimSpace(query))
	return strings.HasPrefix(value, "select substr(") && strings.Contains(value, "from workspace_states")
}

func assertRootBytes(t *testing.T, root *metadataInlineRoot, raw string) {
	t.Helper()
	if root.source.size != int64(len(raw)) {
		t.Fatal("captured root changed byte length", root.source.size, len(raw))
	}
	buffer := make([]byte, metadataRecordChunkBytes)
	for offset := int64(0); offset < int64(len(raw)); {
		count := int(min(int64(len(buffer)), int64(len(raw))-offset))
		if n, err := root.source.ReadAt(buffer[:count], offset); err != nil || n != count ||
			!bytes.Equal(buffer[:count], []byte(raw[offset:offset+int64(count)])) {
			t.Fatal("captured root changed complete native SQL bytes", offset, n, err)
		}
		offset += int64(count)
	}
}

func TestInlineRootCopiesOnceAndBorrows(t *testing.T) {
	for _, size := range []int{32, 3 << 20} {
		t.Run(map[bool]string{true: "large", false: "small"}[size > 32], func(t *testing.T) {
			body, err := json.Marshal(strings.Repeat("x", size))
			if err != nil {
				t.Fatal(err)
			}
			raw := `{"workspace":{"id":"stored","name":"First"},"settings":{"opaque":` + string(body) +
				`},"viewerRole":"earlier","viewerRole":"final","_flowCollections":{"projects":"array"}}`
			f, view, raw := inlineRootSpoolFixture(t, raw)
			workspace := f.data.Workspace.URLKey
			queries := 0
			ctx := WithSQLStatementObserver(t.Context(), func(query string) {
				if inlineRootSpoolRootQuery(query) {
					queries++
				}
			})
			tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			disk, work, decodes := metadataLogicalDiskUsed.Load(), view.MetadataWorkUsedForTesting(), view.WorkspaceMetadataDecodes()
			root, err := view.scanMetadataInlineRoot(ctx, tx, workspace, int64(len(raw)))
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			path := root.spool.file.Name()
			expected := (len(raw) + metadataRecordChunkBytes - 1) / metadataRecordChunkBytes
			if queries != expected || metadataLogicalDiskUsed.Load()-disk != int64(len(raw)) {
				t.Fatal("root capture did not make exactly one bounded SQL copy", queries, expected)
			}
			ownedWork := view.MetadataWorkUsedForTesting() - work
			if ownedWork <= 0 || ownedWork > 256<<10 || view.WorkspaceMetadataDecodes() != decodes {
				t.Fatal("body size changed fixed root work or caused native hydration")
			}
			for range 3 {
				assertRootBytes(t, root, raw)
				shapes, err := root.shapes()
				if err != nil || !reflect.DeepEqual(shapes, map[string]string{"projects": "array"}) {
					t.Fatal("captured manifest differs", shapes, err)
				}
			}
			borrowCtx := withMetadataInlineRootCapture(ctx, root)
			borrowed, err := view.scanMetadataInlineRoot(borrowCtx, tx, workspace, int64(len(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if borrowed == root || !reflect.DeepEqual(root.fields, borrowed.fields) {
				borrowed.Close()
				t.Fatal("borrowed root lost its original occurrence ranges")
			}
			assertRootBytes(t, borrowed, raw)
			borrowed.Close()
			borrowed.Close()
			if queries != expected || view.MetadataWorkUsedForTesting()-work != ownedWork {
				t.Fatal("borrow reread SQL or released the original owner's work", queries)
			}
			assertRootBytes(t, root, raw)
			root.Close()
			root.Close()
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) ||
				metadataLogicalDiskUsed.Load() != disk || view.MetadataWorkUsedForTesting() != work {
				t.Fatal("root Close retained its file, disk or work", err)
			}
		})
	}
}

func TestInlineRootMatchesExistingScanner(t *testing.T) {
	f, view, _ := inlineRootSpoolFixture(t, `{}`)
	workspace := f.data.Workspace.URLKey
	type scannerCase struct {
		name, raw string
		want      error
		omitLast  bool
	}
	cases := []scannerCase{
		{name: "known", raw: `{"workspace":{"id":"first"},"workspace":{"id":"last"},"settings":null,"_flowCollections":{}}`},
		{name: "escaped-key", raw: `{"\u0077orkspace":{"id":"stored"},"settings":{"html":"<>&","zero":"\u0000","literal":"\\u0000"},"_flowCollections":{"projects":"array"}}`},
		{name: "unknown", raw: `{"workspace":{},"newUnknownField":[1,2,3]}`, want: ErrBoundedMetadataCoverage},
		{name: "case-sensitive-unknown", raw: `{"Workspace":{"id":"stored"}}`, want: ErrBoundedMetadataCoverage},
	}
	if f.dialect == "postgres" {
		// The trigger requires valid JSON. Exercise the end check with stored
		// whitespace and the truncation check with a shorter view of a stored root.
		cases = append(cases,
			scannerCase{name: "trailing-whitespace", raw: "{\"workspace\":{}} \r\n\t"},
			scannerCase{name: "truncated-snapshot", raw: `{"workspace":{"id":"stored"}}`, want: io.ErrUnexpectedEOF, omitLast: true},
		)
	} else {
		cases = append(cases,
			scannerCase{name: "trailing", raw: `{"workspace":{}} false`, want: errMetadataCollectionJSON},
			scannerCase{name: "truncated", raw: `{"workspace":{"id":"stored"}`, want: io.ErrUnexpectedEOF},
		)
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			raw := putInlineRootFixture(t, f, test.raw)
			size := int64(len(raw))
			if test.omitLast {
				size--
			}
			tx, err := view.db.BeginTx(t.Context(), metadataReadOptions(view.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// This is the original SQL-backed source with the unchanged
			// scanner, retained as an independent reader differential.
			snapshot := &metadataCollectionSnapshot{store: view, tx: tx, workspace: workspace}
			old := &metadataInlineRoot{
				ctx: t.Context(), fields: map[string]metadataCollectionRange{},
				source: &metadataInlineRootReader{
					ctx: t.Context(), size: size,
					source: &metadataSnapshotReaderAt{ctx: t.Context(), snapshot: snapshot, size: size},
				},
			}
			oldErr := old.scan()
			disk, work := metadataLogicalDiskUsed.Load(), view.MetadataWorkUsedForTesting()
			current, currentErr := view.scanMetadataInlineRoot(t.Context(), tx, workspace, size)
			defer current.Close()
			if !errors.Is(oldErr, test.want) || !errors.Is(currentErr, test.want) ||
				oldErr != nil && oldErr.Error() != currentErr.Error() {
				t.Fatal("unexpected SQL-backed and detached scanner results", oldErr, currentErr, "want", test.want)
			}
			if oldErr == nil {
				if current == nil || !reflect.DeepEqual(old.fields, current.fields) {
					t.Fatal("detaching root changed exact occurrence ranges")
				}
				assertRootBytes(t, current, raw)
				current.Close()
			} else if current != nil {
				t.Fatal("failed root validation exposed a partially captured root")
			}
			if metadataLogicalDiskUsed.Load() != disk || view.MetadataWorkUsedForTesting() != work {
				t.Fatal("scanner success/error retained the detached root")
			}
		})
	}
}

func TestInlineRootCancellationAndFailures(t *testing.T) {
	raw := `{"workspace":{"id":"stored"},"settings":{"opaque":"` + strings.Repeat("x", 3*metadataRecordChunkBytes) + `"}}`
	f, view, raw := inlineRootSpoolFixture(t, raw)
	workspace := f.data.Workspace.URLKey
	for _, moment := range []string{"before", "during-copy", "after-capture", "short-read", "work-denial", "disk-denial"} {
		t.Run(moment, func(t *testing.T) {
			cancelled, cancel := context.WithCancel(t.Context())
			defer cancel()
			queries := 0
			ctx := WithSQLStatementObserver(cancelled, func(query string) {
				if inlineRootSpoolRootQuery(query) {
					queries++
					if moment == "during-copy" && queries == 2 {
						cancel()
					}
				}
			})
			tx, err := view.db.BeginTx(t.Context(), metadataReadOptions(view.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			disk, work := metadataLogicalDiskUsed.Load(), view.MetadataWorkUsedForTesting()
			size, want := int64(len(raw)), error(nil)
			switch moment {
			case "before":
				cancel()
				want = context.Canceled
			case "during-copy":
				want = context.Canceled
			case "short-read":
				size++
				want = io.ErrUnexpectedEOF
			case "work-denial":
				previous := view.metadataResidency.work.limit
				view.metadataResidency.work.limit = work + 1
				defer func() { view.metadataResidency.work.limit = previous }()
				want = ErrMetadataWorkBudget
			case "disk-denial":
				limit := metadataLogicalDiskCap()
				metadataLogicalDiskUsed.Add(limit)
				defer metadataLogicalDiskUsed.Add(-limit)
				disk += limit
				want = ErrRecordSpoolBudget
			}
			root, err := view.scanMetadataInlineRoot(ctx, tx, workspace, size)
			if moment == "after-capture" {
				if err != nil || root == nil {
					t.Fatal(err)
				}
				captured := queries
				cancel()
				if _, err := root.source.ReadAt(make([]byte, 1), 0); !errors.Is(err, context.Canceled) || queries != captured {
					root.Close()
					t.Fatal("detached root ignored cancellation or returned to SQL", err)
				}
				root.Close()
			} else if !errors.Is(err, want) || root != nil {
				if root != nil {
					root.Close()
				}
				t.Fatal("root capture changed its admission/read error", err, want)
			}
			if metadataLogicalDiskUsed.Load() != disk || view.MetadataWorkUsedForTesting() != work {
				t.Fatal("cancelled or failed capture retained disk or work")
			}
		})
	}
}

func TestInlineRootCaptureBindingAndLifetime(t *testing.T) {
	raw := `{"workspace":{"id":"stored","name":"Before"},"_flowCollections":{}}`
	f, view, raw := inlineRootSpoolFixture(t, raw)
	workspace := f.data.Workspace.URLKey
	queries := 0
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if inlineRootSpoolRootQuery(query) {
			queries++
		}
	})
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	root, err := view.scanMetadataInlineRoot(ctx, tx, workspace, int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	captured, borrowCtx := queries, withMetadataInlineRootCapture(ctx, root)
	for _, test := range []struct {
		name, workspace string
		store           *SQLiteStore
		tx              *sqlTx
		size            int64
	}{
		{"foreign-store", workspace, f.SQLiteStore, tx, int64(len(raw))},
		{"foreign-transaction", workspace, view, &sqlTx{database: view.db, dialect: view.dialect}, int64(len(raw))},
		{"foreign-workspace", workspace + "-foreign", view, tx, int64(len(raw))},
		{"foreign-size", workspace, view, tx, int64(len(raw)) + 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			borrowed, err := test.store.scanMetadataInlineRoot(borrowCtx, test.tx, test.workspace, test.size)
			if !errors.Is(err, ErrMetadataRecordQuery) || borrowed != nil || queries != captured {
				if borrowed != nil {
					borrowed.Close()
				}
				t.Fatal("root capture escaped its store/transaction/workspace/size binding", err)
			}
		})
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// A successful capture is detached from SQL and keeps the original bytes
	// even after its caller ends that transaction.
	assertRootBytes(t, root, raw)
	if queries != captured {
		t.Fatal("detached root retained a SQL reader")
	}
	root.Close()
	borrowed, err := view.scanMetadataInlineRoot(borrowCtx, tx, workspace, int64(len(raw)))
	if !errors.Is(err, ErrMetadataRecordQuery) || borrowed != nil || queries != captured {
		if borrowed != nil {
			borrowed.Close()
		}
		t.Fatal("closed root capture was reused", err)
	}
}
