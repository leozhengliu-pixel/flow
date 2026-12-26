package store

import (
	"database/sql"
	"strings"
	"testing"
)

func TestResidentCacheHits(t *testing.T) {
	f, view, tx := residentScannerFixture(t)
	// The fixture writes, but nothing changes its rows during a scan.
	tx.repeatableRead = metadataReadOptions(f.dialect).Isolation == sql.LevelRepeatableRead
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const field = "workspaceSettings"
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=?", workspace, field); err != nil {
		t.Fatal(err)
	}
	keys := []string{"welcomeMessage", "WELCOMEMESSAGE", "WelcomeMessage"}
	values := []string{`"first"`, `"second"`, `"third"`}
	for i, key := range keys {
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)",
			workspace, field, key, i, []byte(values[i])); err != nil {
			t.Fatal(err)
		}
	}
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	r := view.metadataResidency
	key := func(i int) metadataResidentCacheKey {
		return metadataResidentCacheKey{workspace, stamp.workspaceID, stamp.revision, field, keys[i]}
	}
	// Put the hits in reverse order. Looking them up should promote them
	// in header order, before the middle alias is loaded from SQL.
	for _, i := range []int{2, 0} {
		r.cacheRow(key(i), metadataCacheRow{Field: field, Key: keys[i], Order: i, Data: []byte(values[i])})
	}
	first, last := r.cache[key(0)], r.cache[key(2)]
	if first == nil || last == nil {
		t.Fatal("missing initial cache entries")
	}
	scan := func(wantDetails int, evict bool) {
		t.Helper()
		details, pages := 0, 0
		traced := WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "SELECT record_key,collection_order,") && strings.Contains(q, "CASE WHEN") {
				details++
				if evict {
					// A different reader evicts the first hit while the
					// missing body is being fetched on this connection.
					r.mu.Lock()
					r.removeCacheEntry(first)
					r.mu.Unlock()
				}
			}
		})
		err := view.scanResidentMetadataField(traced, tx, workspace, field, stamp, func(rows []metadataCacheRow) error {
			pages++
			if len(rows) != len(keys) {
				t.Fatalf("got %d rows", len(rows))
			}
			for i, row := range rows {
				if row.Key != keys[i] || row.Order != i || string(row.Data) != values[i] {
					t.Fatalf("alias %d out of order or changed: %+v", i, row)
				}
				row.Data[0] = '!'
			}
			return nil
		})
		if err != nil || pages != 1 || details != wantDetails {
			t.Fatalf("pages=%d detail queries=%d want=%d err=%v", pages, details, wantDetails, err)
		}
	}
	scan(1, false)
	middle := r.cache[key(1)]
	if middle == nil || r.lru.Front() != middle || middle.Next() != last || last.Next() != first {
		t.Fatal("mixed page replaced a hit or changed the eviction order")
	}
	full := r.cacheBytes
	scan(0, false)
	if r.cacheBytes != full || r.lru.Front() != last || last.Next() != middle || middle.Next() != first {
		t.Fatal("warm page replaced a hit or changed the eviction order")
	}
	r.mu.Lock()
	r.removeCacheEntry(middle)
	r.mu.Unlock()
	scan(1, true)
	if r.cache[key(0)] != nil || r.cache[key(1)] == nil || r.cache[key(2)] != last {
		t.Fatal("scan restored an evicted hit or missed the SQL fill")
	}
	scan(1, false)
	if r.cacheBytes != full {
		t.Fatalf("refill cost=%d want=%d", r.cacheBytes, full)
	}
}
