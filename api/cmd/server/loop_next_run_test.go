package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// body is a legal multi-byte body with characters JSON escapes.
func loopNextRunBody(seed string, size int) string {
	unit := seed + " <body>&é世\t ; "
	text := strings.Repeat(unit, size/len(unit)+1)[:size]
	for !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text
}

// peak samples a store's admitted metadata work until the
// returned stop, which reports the largest sample.
func loopNextRunPeak(source *store.SQLiteStore) func() int {
	done, peak := make(chan struct{}), 0
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		ticker := time.NewTicker(200 * time.Microsecond)
		defer ticker.Stop()
		for {
			peak = max(peak, source.MetadataWorkUsedForTesting())
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() int {
		close(done)
		wait.Wait()
		return peak
	}
}

func TestLoopNextRunOutcomes(t *testing.T) {
	loopNextRun(t, false)
}

func TestLoopNextRunReopenedOutcomes(t *testing.T) {
	loopNextRun(t, true)
}

func loopNextRun(t *testing.T, reload bool) {
	t.Helper()
	// Reloading the largest seeded row needs additional parser work. The
	// stamp's SQL transaction limit is independent of this allowance.
	t.Setenv("FLOW_METADATA_WORK_BYTES", "536870912")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	// A peer conflict can wake save catch-up on the same store. Drain the
	// fixture's workers so only the stamp uses the measured work budget.
	if err := f.service.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	workspace := f.data.Workspace.URLKey
	reader := &scaleDatabase{config: config}
	t.Cleanup(func() {
		if reader.reader != nil {
			_ = reader.reader.Close()
		}
	})
	prefix := idgen.New("sw421-")
	target, other := prefix+"target", prefix+"other"
	at := time.Date(2026, 11, 16, 1, 2, 3, 0, time.UTC)
	next := time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC)
	york, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw421_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: prefix + "hook", Enabled: true, URL: "https://example.test/sw421"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	loop := func(id string) domain.Loop {
		return domain.Loop{ID: id, Name: "Loop " + id, Status: "published", Enabled: true, Level: "workspace", TriggerType: "schedule",
			TriggerConfig: map[string]any{"unit": "day", "interval": 1, "time": "09:00", "timezone": "UTC"}, Instructions: "Reply.",
			InstructionsData: map[string]any{"type": "doc", "native": int64(9007199254740993)}, ConnectorIDs: []string{"c"},
			Creator: f.data.Viewer, OwnerID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at, PublishedAt: &at}
	}
	instructions := func(size int) func(*domain.Bootstrap) {
		return func(data *domain.Bootstrap) {
			data.Loops[1].Instructions = loopNextRunBody("legal large loop instructions", size)
		}
	}
	earlier := next.Add(-24 * time.Hour)
	cases := []struct {
		name              string
		seed              func(*domain.Bootstrap)
		loopID            string
		next              time.Time
		peer              func(*domain.Loop)
		raw               int // instructions written to the canonical row directly
		refused           bool
		missing           bool
		sqlite, duplicate bool
	}{
		{name: "small", next: next},
		{name: "named-time-zone", next: time.Date(2026, 11, 18, 9, 0, 0, 0, york)},
		{name: "unchanged-next-run", next: next, seed: func(data *domain.Bootstrap) { data.Loops[1].NextRunAt = &next }},
		{name: "just-above-large-row", next: next, seed: instructions(300 << 10)},
		{name: "large-4mib", next: next, seed: instructions(4 << 20)},
		{name: "large-at-max", next: next, seed: instructions(15 << 20)},
		{name: "large-time-zone-earlier", next: earlier.In(york), seed: instructions(4 << 20)},
		{name: "duplicate-occurrences", next: next, duplicate: true, seed: func(data *domain.Bootstrap) {
			second := loop(target)
			second.Name, second.Instructions = "Second occurrence", loopNextRunBody("second", 300<<10)
			data.Loops = append(data.Loops, second)
			data.Loops[1].Instructions = loopNextRunBody("first", 2<<20)
		}},
		{name: "missing-loop", next: next, loopID: prefix + "missing", missing: true},
		{name: "peer-renamed-large", next: next, seed: instructions(4 << 20), sqlite: true,
			peer: func(item *domain.Loop) { item.Name = "Peer renamed loop" }},
		{name: "peer-scheduled-conflict-large", next: next, seed: instructions(4 << 20), sqlite: true,
			peer: func(item *domain.Loop) { item.NextRunAt = &earlier }},
		{name: "peer-scheduled-conflict-small", next: next, sqlite: true,
			peer: func(item *domain.Loop) { item.NextRunAt = &earlier }},
		{name: "over-write-budget", next: next, raw: 24 << 20, refused: true, sqlite: true},
	}
	query := func(t *testing.T, statement string, args ...any) [][]any {
		t.Helper()
		if reader.reader == nil {
			_ = reader.query(t, `SELECT 1 FROM workspace_states WHERE workspace_key=?`, workspace).Close()
		}
		if config.Driver == "postgres" || config.Driver == "postgresql" {
			statement = scaleDB{driver: "postgres"}.rebind(statement)
		}
		rows, err := reader.reader.QueryContext(context.Background(), statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var result [][]any
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for index := range values {
				pointers[index] = &values[index]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			for index, value := range values {
				if raw, ok := value.([]byte); ok {
					values[index] = string(raw)
				}
			}
			result = append(result, values)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return result
	}
	// Rewrite the canonical row after the serving store installs its image.
	rewrite := func(t *testing.T, edit func(*domain.Loop)) {
		t.Helper()
		rows := query(t, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='loops' AND record_key=?`, workspace, target)
		if len(rows) != 1 {
			t.Fatal("canonical loop row missing")
		}
		var item domain.Loop
		if err := json.Unmarshal([]byte(rows[0][0].(string)), &item); err != nil {
			t.Fatal(err)
		}
		edit(&item)
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reader.reader.ExecContext(context.Background(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='loops' AND record_key=?`, raw, workspace, target); err != nil {
			t.Fatal(err)
		}
		repairFixtureJournal(t, repo)
	}
	const recordsSQL = `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('loops','loopVersions') ORDER BY field,collection_order,record_key`
	const searchSQL = `SELECT field,record_key,content FROM metadata_search_documents WHERE workspace_key=? AND field='loops' ORDER BY field,record_key`
	const rootSQL = `SELECT data FROM workspace_states WHERE workspace_key=?`
	workspaceID := f.data.Workspace.ID
	for _, spec := range cases {
		t.Run(spec.name, func(t *testing.T) {
			if spec.sqlite && config.Driver != "sqlite" {
				t.Skip("canonical row rewrites use SQLite placeholders; the other cases cover the configured database")
			}
			if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw421_reset", "", nil, func(data *domain.Bootstrap) error {
				data.Loops = []domain.Loop{loop(other), loop(target)}
				data.LoopVersions = []domain.LoopVersion{{ID: other + "_v1", LoopID: other, Version: 1}}
				if spec.seed != nil {
					spec.seed(data)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if spec.raw > 0 {
				rewrite(t, func(item *domain.Loop) { item.Instructions = loopNextRunBody("over the write budget", spec.raw) })
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			source := repo
			if reload {
				var err error
				source, err = store.OpenDatabaseContext(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = source.Close() })
			}
			if spec.peer != nil {
				rewrite(t, spec.peer)
			}
			before, search, root := query(t, recordsSQL, workspace), query(t, searchSQL, workspace), query(t, rootSQL, workspace)
			head := issueGoldenHead(t, repo, workspace)
			cursor, err := source.RecordJournalHead(t.Context(), workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			beforeJournal, err := source.ReadCommittedChanges(t.Context(), workspaceID, cursor, 10, store.MetadataRecordPageMaxBytes)
			if err != nil || beforeJournal.ResyncRequired || beforeJournal.AuthzEpoch == "" {
				t.Fatalf("loop journal fixture is unready: %+v %v", beforeJournal, err)
			}
			var hooks []domain.DomainEvent
			var live []domain.RealtimeEvent
			source.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
			source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { live = append(live, event) })
			decodes := source.WorkspaceMetadataDecodes()
			loopID := firstNonEmpty(spec.loopID, target)
			stopPeak := loopNextRunPeak(source)
			var stampErr, wantErr error
			switch {
			case spec.refused, spec.missing:
				wantErr = errNotFound
				if spec.refused {
					wantErr = store.ErrTransactionWriteBudget
				}
				stampErr = source.MutateLoopNextRun(t.Context(), workspace, loopID, func(data *domain.Bootstrap) error {
					item := loopByID(data, loopID)
					if item == nil {
						return errNotFound
					}
					item.NextRunAt = &spec.next
					return nil
				})
			default:
				(&server{store: source}).setLoopNextRun(workspace, loopID, spec.next, nil)
			}
			peak := stopPeak()
			t.Logf("reload=%t peak_work=%d", reload, peak)
			source.SetWebhookSink(nil)
			source.SetRealtimeSink(nil)
			if !errors.Is(stampErr, wantErr) {
				t.Fatalf("loop schedule error %v, want %v", stampErr, wantErr)
			}
			if decoded, used := source.WorkspaceMetadataDecodes()-decodes, source.MetadataWorkUsedForTesting(); decoded != 0 || used != 0 {
				t.Fatalf("loop stamp decoded complete metadata %d times and retained %d bytes", decoded, used)
			}
			if wantErr == nil && peak > 256<<20 {
				t.Fatalf("loop stamp exceeded the default work budget: %d bytes", peak)
			}
			changes, err := source.WorkspaceChanges(t.Context(), workspaceID, head, 10)
			if err != nil || changes.ResyncRequired || changes.HasMore {
				t.Fatal("could not replay loop changes", err)
			}
			journal, err := source.ReadCommittedChanges(t.Context(), workspaceID, cursor, 10, store.MetadataRecordPageMaxBytes)
			if err != nil || journal.ResyncRequired || journal.HasMore || journal.AuthzEpoch != beforeJournal.AuthzEpoch {
				t.Fatalf("loop stamp journal or epoch changed unexpectedly: %+v %v", journal, err)
			}
			after, afterRoot := query(t, recordsSQL, workspace), query(t, rootSQL, workspace)
			if !reflect.DeepEqual(search, query(t, searchSQL, workspace)) {
				t.Fatal("loop stamp changed search documents")
			}
			if !spec.duplicate && !reflect.DeepEqual(root, afterRoot) {
				t.Fatal("loop stamp changed workspace root")
			}
			if wantErr != nil {
				if changes.Head != head || len(changes.Records)+len(hooks)+len(live) != 0 || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeJournal, journal) {
					t.Fatal("refused schedule stamp changed persisted state or publication")
				}
				return
			}
			var previous json.RawMessage
			if spec.duplicate {
				if !reflect.DeepEqual(before, after) {
					t.Fatal("inline stamp changed canonical point rows")
				}
				previous = checkInlineLoopSchedule(t, root[0][0].(string), afterRoot[0][0].(string), target, spec.next)
			} else {
				previous = checkLoopScheduleRows(t, before, after, target, spec.next)
			}
			if changes.Head != head+1 || len(changes.Records) != 1 || len(hooks) != 1 || len(live) != 1 {
				t.Fatalf("expected one committed schedule event and both publications, got %d/%d/%d", len(changes.Records), len(hooks), len(live))
			}
			change := changes.Records[0]
			event := change.Event
			if change.Seq != head+1 || event.Type != "loop.scheduled" || event.AggregateID != target || string(event.Payload) != "null" ||
				hooks[0].ID != event.ID || hooks[0].Type != event.Type || hooks[0].AggregateID != target ||
				live[0].ID != event.ID || live[0].Type != event.Type || live[0].AggregateID != target {
				t.Fatal("schedule event or publication identity changed")
			}
			storedEvent := query(t, `SELECT COALESCE(previous_values,'') FROM domain_events WHERE id=?`, event.ID)
			if !reflect.DeepEqual(storedEvent, [][]any{{string(previous)}}) || !bytes.Equal(hooks[0].PreviousValues, previous) || !bytes.Equal(hooks[0].Snapshot, live[0].Payload) {
				t.Fatalf("schedule previous values or snapshot changed: row=%v hook=%s want=%s", storedEvent, hooks[0].PreviousValues, previous)
			}
			var payload struct {
				Entity domain.Loop `json:"entity"`
			}
			if err := json.Unmarshal(live[0].Payload, &payload); err != nil || payload.Entity.ID != target || payload.Entity.NextRunAt == nil || !payload.Entity.NextRunAt.Equal(spec.next) {
				t.Fatal("realtime did not include the scheduled loop", err)
			}
			sequence, err := source.RecordJournalEventSeq(t.Context(), event.ID)
			if err != nil || sequence == cursor || journal.Next != sequence || journal.Head != sequence || len(journal.Transactions) != 1 || journal.Transactions[0].Seq != sequence {
				t.Fatalf("schedule event did not map to one replay transaction: cursor=%s seq=%s next=%s transactions=%d err=%v", cursor, sequence, journal.Next, len(journal.Transactions), err)
			}
		})
	}
}

func checkLoopScheduleRows(t *testing.T, before, after [][]any, target string, next time.Time) json.RawMessage {
	t.Helper()
	if len(before) != len(after) || len(before) < 3 {
		t.Fatalf("loop stamp changed the collection size: %d to %d", len(before), len(after))
	}
	var previous json.RawMessage
	stamped := false
	for i, row := range before {
		if stamped || row[0] != "loops" || row[1] != target {
			if !reflect.DeepEqual(row, after[i]) {
				t.Fatalf("loop stamp changed unrelated row %s/%s at ordinal %v", row[0], row[1], row[2])
			}
			continue
		}
		stamped = true
		if !reflect.DeepEqual(row[:3], after[i][:3]) {
			t.Fatal("loop stamp changed row identity or order")
		}
		previous = checkLoopScheduleRecord(t, []byte(row[3].(string)), []byte(after[i][3].(string)), next)
	}
	if !stamped {
		t.Fatal("schedule fixture target missing")
	}
	return previous
}

func checkInlineLoopSchedule(t *testing.T, before, after, target string, next time.Time) json.RawMessage {
	t.Helper()
	var oldRoot, newRoot map[string]json.RawMessage
	if err := json.Unmarshal([]byte(before), &oldRoot); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(after), &newRoot); err != nil {
		t.Fatal(err)
	}
	var oldLoops, newLoops []json.RawMessage
	if err := json.Unmarshal(oldRoot["loops"], &oldLoops); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(newRoot["loops"], &newLoops); err != nil {
		t.Fatal(err)
	}
	delete(oldRoot, "loops")
	delete(newRoot, "loops")
	if !reflect.DeepEqual(oldRoot, newRoot) || len(oldLoops) != 3 || len(newLoops) != 3 {
		t.Fatal("inline schedule changed unrelated fields or the loop count")
	}
	var second struct{ ID, Name string }
	if err := json.Unmarshal(newLoops[2], &second); err != nil || second.ID != target || second.Name != "Second occurrence" {
		t.Fatalf("duplicate occurrence moved: %+v %v", second, err)
	}
	for _, ordinal := range []int{0, 2} {
		var before, after domain.Loop
		if err := json.Unmarshal(oldLoops[ordinal], &before); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(newLoops[ordinal], &after); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("inline schedule changed an unselected loop at ordinal %d", ordinal)
		}
	}
	return checkLoopScheduleRecord(t, oldLoops[1], newLoops[1], next)
}

func checkLoopScheduleRecord(t *testing.T, before, after []byte, next time.Time) json.RawMessage {
	t.Helper()
	var oldRow, newRow map[string]json.RawMessage
	if err := json.Unmarshal(before, &oldRow); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(after, &newRow); err != nil {
		t.Fatal(err)
	}
	stamp, err := next.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var previous json.RawMessage
	if old := oldRow["nextRunAt"]; !bytes.Equal(old, stamp) {
		if len(old) != 0 {
			previous, err = json.Marshal(map[string]json.RawMessage{"nextRunAt": old})
			if err != nil {
				t.Fatal(err)
			}
		}
		// A modified point row passes through the domain loop codec, including
		// its standard JSON representation of generic instruction values.
		if bytes.Equal(oldRow["instructionsData"], []byte(`{"native":9007199254740993,"type":"doc"}`)) {
			oldRow["instructionsData"] = json.RawMessage(`{"native":9007199254740992,"type":"doc"}`)
		}
	}
	oldRow["nextRunAt"] = stamp
	if !reflect.DeepEqual(oldRow, newRow) {
		var fields []string
		for name, raw := range newRow {
			if !bytes.Equal(oldRow[name], raw) {
				fields = append(fields, name)
			}
		}
		for name := range oldRow {
			if _, ok := newRow[name]; !ok {
				fields = append(fields, name)
			}
		}
		slices.Sort(fields)
		t.Fatalf("first loop stamp mismatch in fields %v (nextRunAt=%s, instructionsData=%s)", fields, newRow["nextRunAt"], newRow["instructionsData"])
	}
	return previous
}
