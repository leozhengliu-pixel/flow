package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func fenceFixture(t *testing.T) (scaleFixture, *SQLiteStore, string, *metadataLogicalSource) {
	t.Helper()
	f, view, workspace := coldIncrementalFixture(t)
	known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, workspace})
	if !ok {
		t.Fatal("no known publication")
	}
	t.Cleanup(known.source.Release)
	if known.source.fenceState.Load() != known.state {
		t.Fatal("published source did not retain its own versions")
	}
	return f, view, workspace, known.source
}

func beginFenceTx(t *testing.T, repo *SQLiteStore) *sqlTx {
	t.Helper()
	tx, err := repo.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func TestRecordFenceSnapshot(t *testing.T) {
	f, view, workspace, source := fenceFixture(t)
	ctx := t.Context()
	a, b := RecordKey{"projects", "ci-project-00"}, RecordKey{"projects", "ci-project-01"}
	absent := RecordKey{"projects", "fence-never"}
	version, ok, err := source.versionOf(a.Kind, a.ID)
	if err != nil || !ok || version < 1 {
		t.Fatalf("source version %d found %v: %v", version, ok, err)
	}
	check := func(read, write []RecordKey, want ...metadataRecordKey) {
		t.Helper()
		tx := beginFenceTx(t, f.SQLiteStore)
		defer tx.Rollback()
		err := fenceRecords(tx, workspace, read, write, source)
		if len(want) == 0 {
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			return
		}
		keys, ok := conflictedMetadataKeys(err)
		if !ok || !errors.Is(err, ErrConcurrentWrite) || !slices.Equal(keys, want) {
			t.Fatalf("conflict %v keys %v, want %v", err, keys, want)
		}
	}
	check([]RecordKey{b, a, absent}, []RecordKey{a, a})
	if v, deleted, err := f.RecordVersion(ctx, workspace, absent); err != nil || deleted || v != "" {
		t.Fatalf("absent read exposed %q deleted=%v: %v", v, deleted, err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	if err := fenceFields(tx, workspace, []string{"labels", "labels"}, source); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	putCaptureRecord(t, f.SQLiteStore, workspace, a.ID, "peer")
	if err := view.ReloadWorkspaceFromSQLForTesting(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := source.versionOf(a.Kind, a.ID); !ok || v != version || err != nil {
		t.Fatalf("old source drifted to %d: %v", v, err)
	}
	check(nil, []RecordKey{b})
	want := metadataRecordKey{a.Kind, a.ID}
	check([]RecordKey{a}, []RecordKey{b}, want)
	check(nil, []RecordKey{a}, want)
	check([]RecordKey{a}, []RecordKey{a, a}, want)
	tx = beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, workspace, "labels", "fence-label", domain.IssueLabel{ID: "fence-label", Name: "New"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = beginFenceTx(t, f.SQLiteStore)
	if err := fenceFields(tx, workspace, []string{"labels"}, source); !errors.Is(err, errFieldVersionConflict) || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("collection conflict: %v", err)
	}
	if err := fenceRecords(tx, workspace, []RecordKey{b}, nil, nil); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("nil source: %v", err)
	}
	if err := fenceRecords(tx, workspace, []RecordKey{b}, nil, &metadataLogicalSource{}); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("unbound source: %v", err)
	}
	if err := fenceRecords(tx, "other", []RecordKey{b}, nil, source); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("workspace mismatch: %v", err)
	}
}

func TestRecordFenceMissingDeleteRecreate(t *testing.T) {
	f, _, workspace, source := fenceFixture(t)
	ctx := t.Context()
	key := RecordKey{"projects", "fence-create"}
	tx := beginFenceTx(t, f.SQLiteStore)
	keys := []RecordKey{key, {"projects", "fence-unused"}}
	if err := fenceRecords(tx, workspace, nil, keys, source); err != nil {
		t.Fatal(err)
	}
	journalScalePut(t, tx, workspace, key.Kind, key.ID, domain.Project{ID: key.ID, Name: "Created"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertVersion := func(k RecordKey, want string, tombstone bool) {
		t.Helper()
		if v, deleted, err := f.RecordVersion(ctx, workspace, k); err != nil || v != want || deleted != tombstone {
			t.Fatalf("version of %v: %q deleted=%v error %v, want %q deleted=%v", k, v, deleted, err, want, tombstone)
		}
	}
	assertVersion(key, "1", false)
	assertVersion(keys[1], "", false)
	reject := func() {
		t.Helper()
		tx := beginFenceTx(t, f.SQLiteStore)
		defer tx.Rollback()
		err := fenceRecords(tx, workspace, nil, keys, source)
		got, ok := conflictedMetadataKeys(err)
		if !ok || !slices.Equal(got, []metadataRecordKey{{key.Kind, key.ID}}) {
			t.Fatalf("missing create conflict: %v (%v)", got, err)
		}
	}
	reject()
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", workspace, key.Kind, key.ID); err != nil {
		t.Fatal(err)
	}
	assertVersion(key, "2", true)
	tx = beginFenceTx(t, f.SQLiteStore)
	if err := fenceRecords(tx, workspace, keys, nil, source); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertVersion(key, "2", true)
	putCaptureRecord(t, f.SQLiteStore, workspace, key.ID, "recreated")
	assertVersion(key, "3", false)
	reject()
}

func TestRecordFenceMixedBatch(t *testing.T) {
	f, _, workspace, source := fenceFixture(t)
	var read, write []RecordKey
	for i := range recordFenceBatch + 1 {
		read = append(read, RecordKey{"projects", fmt.Sprintf("fence-r-%04d", i)})
		write = append(write, RecordKey{"projects", fmt.Sprintf("fence-w-%04d", i)})
	}
	read = append(read, write[0])
	tx := beginFenceTx(t, f.SQLiteStore)
	if err := fenceRecords(tx, workspace, read, write, source); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM record_versions WHERE workspace_key=? AND version=0", workspace).Scan(&count); err != nil || count != 0 {
		t.Fatalf("reservations leaked %d: %v", count, err)
	}
	for _, key := range []RecordKey{read[recordFenceBatch], write[recordFenceBatch]} {
		putCaptureRecord(t, f.SQLiteStore, workspace, key.ID, key.ID)
	}
	tx = beginFenceTx(t, f.SQLiteStore)
	err := fenceRecords(tx, workspace, read, write, source)
	keys, ok := conflictedMetadataKeys(err)
	if !ok || !slices.Equal(keys, []metadataRecordKey{{"projects", read[recordFenceBatch].ID}, {"projects", write[recordFenceBatch].ID}}) {
		t.Fatalf("mixed conflict keys %v: %v", keys, err)
	}
}

func TestRecordFenceColdFieldGuard(t *testing.T) {
	if !slices.Equal(fenceableFields, []string{"teams", "users", "states", "labels", "workspaceSettings", "teamSettings", "projectStatuses"}) {
		t.Fatalf("review field fences: %v", fenceableFields)
	}
	for _, field := range []string{"projects", "documents", "initiatives", "integrationConnections", "unknown"} {
		if err := fenceFields(nil, "", []string{"teams", field}, nil); !errors.Is(err, ErrMetadataRecordQuery) {
			t.Fatalf("accepted %q: %v", field, err)
		}
	}
}

func TestRecordFenceLocks(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("SQLite serializes writer transactions")
	}
	f, _, workspace, source := fenceFixture(t)
	u, err := url.Parse(config.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if config.Driver == "mysql" {
		q.Set("innodb_lock_wait_timeout", "1")
	} else {
		q.Set("lock_timeout", "200")
	}
	u.RawQuery = q.Encode()
	config.URL = u.String()
	waiter, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer waiter.Close()
	a, b := []RecordKey{{"projects", "ci-project-00"}}, []RecordKey{{"projects", "ci-project-01"}}
	missing, other := []RecordKey{{"projects", "fence-new"}}, []RecordKey{{"projects", "fence-other"}}
	tombstone := []RecordKey{{"projects", "fence-gone"}}
	t.Run("reservation-cleanup-failure", func(t *testing.T) {
		tx := beginFenceTx(t, f.SQLiteStore)
		if err := fenceRecords(tx, workspace, nil, missing, source); err != nil {
			t.Fatal(err)
		}
		// Leave no write budget for the cleanup statement.
		tx.maxTransactionBytes = tx.writtenBytes
		if err := tx.Commit(); !errors.Is(err, ErrTransactionWriteBudget) {
			t.Fatalf("cleanup failure did not abort commit: %v", err)
		}
		if version, deleted, err := f.RecordVersion(t.Context(), workspace, missing[0]); err != nil || deleted || version != "" {
			t.Fatalf("reservation survived rollback: %q, deleted=%v: %v", version, deleted, err)
		}
	})
	putCaptureRecord(t, f.SQLiteStore, workspace, tombstone[0].ID, "removed")
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", workspace, "projects", tombstone[0].ID); err != nil {
		t.Fatal(err)
	}
	t.Run("root-inline", func(t *testing.T) {
		holder := beginFenceTx(t, f.SQLiteStore)
		if err := fenceFields(holder, workspace, []string{"workspaceSettings"}, source); err != nil {
			t.Fatal(err)
		}
		peer := beginFenceTx(t, waiter)
		_, err := peer.ExecContext(t.Context(), "UPDATE workspace_states SET data=? WHERE workspace_key=?", []byte(`{"workspaceSettings":{"guestsAllowed":true}}`), workspace)
		if !databaseLockWait(err) {
			t.Fatalf("root writer must wait for collection fence: %v", err)
		}
	})
	for _, test := range []struct {
		name                             string
		read, write, peerRead, peerWrite []RecordKey
		wait                             bool
	}{
		{"disjoint", nil, a, nil, b, false},
		{"write-write", nil, a, nil, a, true},
		{"read-read", a, nil, a, nil, false},
		{"read-read-tombstone", tombstone, nil, tombstone, nil, false},
		{"read-write", a, nil, nil, a, true},
		{"strongest", a, a, a, nil, true},
		{"missing-disjoint", nil, missing, nil, other, false},
		{"missing-read-write", missing, nil, nil, missing, true},
		{"missing-write-write", nil, missing, nil, missing, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			holder := beginFenceTx(t, f.SQLiteStore)
			if err := fenceRecords(holder, workspace, test.read, test.write, source); err != nil {
				t.Fatal(err)
			}
			peer := beginFenceTx(t, waiter)
			err := fenceRecords(peer, workspace, test.peerRead, test.peerWrite, source)
			if test.wait && !databaseLockWait(err) || !test.wait && err != nil {
				t.Fatalf("wait=%v: %v", test.wait, err)
			}
			if !test.wait {
				if err := peer.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := holder.Commit(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRecordFenceFieldStorage(t *testing.T) {
	f, _, workspace, source := fenceFixture(t)
	ctx := t.Context()
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	var manifest map[string]string
	if err := json.Unmarshal(root[metadataCollectionsKey], &manifest); err != nil {
		t.Fatal(err)
	}
	for _, field := range fenceableFields {
		t.Run(field, func(t *testing.T) {
			state := source.fenceState.Load()
			var count int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field=?", workspace, field).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if state.manifest[field] != manifest[field] || len(state.records[field]) != count {
				t.Fatal("fence snapshot differs from SQL")
			}
			t.Logf("shape=%q rows=%d root bytes=%d", manifest[field], count, len(root[field]))
			tx := beginFenceTx(t, f.SQLiteStore)
			if err := fenceFields(tx, workspace, []string{field}, source); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"record", "root", "shape"} {
				t.Run(mode, func(t *testing.T) {
					tx := beginFenceTx(t, f.SQLiteStore)
					if mode == "record" {
						journalScalePut(t, tx, workspace, field, "field-fence", map[string]string{"id": "field-fence"})
					} else {
						var changed map[string]json.RawMessage
						if err := json.Unmarshal(raw, &changed); err != nil {
							t.Fatal(err)
						}
						if mode == "root" {
							changed[field] = json.RawMessage(`[{"id":"inline"}]`)
							if field == "workspaceSettings" || field == "teamSettings" {
								changed[field] = json.RawMessage(`{"inline":true}`)
							}
						} else {
							var shapes map[string]string
							if err := json.Unmarshal(changed[metadataCollectionsKey], &shapes); err != nil {
								t.Fatal(err)
							}
							if _, ok := shapes[field]; ok {
								delete(shapes, field)
							} else {
								shapes[field] = "array"
							}
							changed[metadataCollectionsKey], _ = json.Marshal(shapes)
						}
						next, err := json.Marshal(changed)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", next, workspace); err != nil {
							t.Fatal(err)
						}
					}
					if err := fenceFields(tx, workspace, []string{field}, source); !errors.Is(err, errFieldVersionConflict) {
						t.Fatalf("undetected %s change: %v", mode, err)
					}
					other := "teams"
					if field == other {
						other = "users"
					}
					if err := fenceFields(tx, workspace, []string{other}, source); err != nil {
						t.Fatalf("unrelated %s: %v", other, err)
					}
				})
			}
		})
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	if _, err := tx.ExecContext(ctx, "UPDATE record_journal_mode SET generation=? WHERE id=1", "changed"); err != nil {
		t.Fatal(err)
	}
	if err := fenceFields(tx, workspace, []string{"teams"}, source); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("generation drift: %v", err)
	}
	if err := fenceRecords(tx, workspace, nil, []RecordKey{{"projects", "ci-project-00"}}, source); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("generation drift: %v", err)
	}
}
