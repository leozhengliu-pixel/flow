package store

import (
	"database/sql"
	"encoding/json"
	"maps"
	"reflect"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A notification can precede journal numbering on a network database. Compare
// both the numbered interval and unnumbered transactions with an independent
// full version scan in the very same snapshot, without forcing a sequencer run.
type coldProjectLogSnapshot struct {
	state   *coldPublishState
	epoch   string
	head    int64
	pending map[string]bool
	changes []CommittedChange
}

func readColdProjectLog(t *testing.T, view *SQLiteStore, ws string, base *coldProjectLogSnapshot) coldProjectLogSnapshot {
	t.Helper()
	ctx := t.Context()
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := checkRecordJournalCoverage(ctx, tx, ws); err != nil {
		t.Fatal(err)
	}
	state, err := view.readColdPublishState(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	id := state.stamp.workspaceID
	epoch, err := readAuthzEpoch(ctx, tx, id)
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || state.generation == "" || epoch == "" {
		t.Fatal("missing publication identity")
	}
	snap := coldProjectLogSnapshot{state: state, epoch: epoch, pending: map[string]bool{}}
	var floor int64
	if err := tx.QueryRowContext(ctx, "SELECT head,pruned FROM workspace_record_journal_heads WHERE workspace_id=?", id).Scan(&snap.head, &floor); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	since := snap.head
	if base != nil {
		since = base.head
	}
	if since < floor || since > snap.head {
		t.Fatalf("journal interval unavailable: floor=%d since=%d head=%d", floor, since, snap.head)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,seq,authz_epoch,CASE WHEN LENGTH(payload)<=? THEN payload END
		FROM record_journal WHERE workspace_id=? AND (seq>? OR seq IS NULL) ORDER BY seq,id LIMIT 101`, MetadataRecordPageMaxBytes, id, since)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	next := since
	bytes := 0
	for rows.Next() {
		var key, recordedEpoch string
		var seq sql.NullInt64
		var raw []byte
		if err := rows.Scan(&key, &seq, &recordedEpoch, &raw); err != nil {
			t.Fatal(err)
		}
		bytes += len(raw) + 512
		if key == "" || seen[key] || len(seen) >= 100 || bytes > MetadataRecordPageMaxBytes {
			t.Fatal("invalid, duplicate or oversized journal page")
		}
		seen[key] = true
		if seq.Valid {
			next++
			if seq.Int64 != next {
				t.Fatalf("journal sequence=%d want=%d", seq.Int64, next)
			}
		} else {
			snap.pending[key] = true
		}
		var change CommittedChange
		if json.Unmarshal(raw, &change) != nil || change.TxID != key || change.AuthzEpoch != recordedEpoch {
			t.Fatal("invalid journal payload or identity")
		}
		if base != nil && !base.pending[key] {
			snap.changes = append(snap.changes, change)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if next != snap.head {
		t.Fatalf("incomplete interval: last=%d head=%d", next, snap.head)
	}
	if base != nil {
		for key := range base.pending {
			if !seen[key] {
				t.Fatal("lost a previously unnumbered transaction")
			}
		}
	}
	return snap
}

func TestColdIncrementalPublicationProjectLog(t *testing.T) {
	for _, mode := range []string{"distinct", "same"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			actor, token := rotationMember(t, f, true)
			view := coldIncrementalReloadedView(t, f, ws)
			base := readColdProjectLog(t, view, ws, nil)
			ids := []string{summaryProjectID, "ci-project-08"}
			if mode == "same" {
				ids[1] = ids[0]
			}
			for i, id := range ids {
				summary := "project edit " + strconv.Itoa(i+1)
				ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
				scope := MetadataRecordScope{Write: []RecordKey{{"projects", id}}}
				ok, err := view.TryProjectSummary(ctx, ws, f.data.Workspace.ID, id, domain.ProjectMutationInput{Summary: &summary}, scope, func(b *domain.Bootstrap) error {
					if len(b.Projects) != 1 || b.Projects[0].ID != id || b.Viewer.ID != actor.ID || b.ViewerRole != "member" {
						return ErrMetadataRecordQuery
					}
					b.Projects[0].Summary = summary
					b.Projects[0].UpdatedAt = time.Now().UTC()
					return nil
				})
				if err != nil || !ok {
					t.Fatalf("edit %d handled=%t err=%v", i+1, ok, err)
				}
				after := readColdProjectLog(t, view, ws, &base)
				checkColdProjectLog(t, base, after, ids[:i+1])
			}
		})
	}
}

func checkColdProjectLog(t *testing.T, base, after coldProjectLogSnapshot, ids []string) {
	t.Helper()
	a, b := base.state, after.state
	revisions := b.stamp.revision - a.stamp.revision
	diff := diffColdPublishStates(a, b)
	t.Logf("edits=%d revisions=%d head=%d->%d pending=%d->%d newTx=%d changedFields=%d sameGeneration=%t sameEpoch=%t", len(ids), revisions, base.head, after.head, len(base.pending), len(after.pending), len(after.changes), len(diff), a.generation == b.generation, base.epoch == after.epoch)
	if a.stamp.workspaceID != b.stamp.workspaceID || a.generation != b.generation || base.epoch != after.epoch || revisions != int64(len(ids)) || len(after.changes) != len(ids) {
		t.Error("project writes changed identity, authority or transaction count")
	}
	expected := map[RecordDelta]int64{}
	edits := map[string]int64{}
	for _, id := range ids {
		row, ok := a.records["projects"][id]
		if !ok || row.version <= 0 {
			t.Fatal("missing baseline project version")
		}
		edits[id]++
		version := row.version + edits[id]
		expected[RecordDelta{Key: RecordKey{"projects", id}, Version: strconv.FormatInt(version, 10)}] = version
	}
	// Reconstruct only the version map. The journal does not supply new
	// ordinals or physical key types. A change in either must fail this test.
	projected := maps.Clone(a.records)
	projected["projects"] = maps.Clone(a.records["projects"])
	for _, change := range after.changes {
		if len(change.Invalidations) != 0 || len(change.Records) != 1 || change.AuthzEpoch != base.epoch {
			t.Errorf("unexpected transaction: records=%d invalidations=%d sameEpoch=%t", len(change.Records), len(change.Invalidations), change.AuthzEpoch == base.epoch)
		}
		for _, delta := range change.Records {
			value, ok := expected[delta]
			if !ok {
				t.Errorf("unexpected journal record kind=%q deleted=%t", delta.Key.Kind, delta.Deleted)
				continue
			}
			delete(expected, delta)
			row := projected["projects"][delta.Key.ID]
			row.version = max(value, row.version)
			projected["projects"][delta.Key.ID] = row
		}
	}
	if len(expected) != 0 || !reflect.DeepEqual(projected, b.records) {
		t.Errorf("journal disagrees with full canonical version scan, missing deltas=%d", len(expected))
	}
	if len(diff) != 1 || diff["projects"] == nil || len(diff["projects"].keys) != len(edits) ||
		!a.manifestRows || !b.manifestRows || !maps.Equal(a.manifest, b.manifest) ||
		!reflect.DeepEqual(a.occurrences, b.occurrences) || !maps.Equal(a.fieldVersions, b.fieldVersions) {
		t.Error("summary changed root, manifest, field counters or another collection")
	}
}
