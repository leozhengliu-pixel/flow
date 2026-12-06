package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

var errMissing = errors.New("loop not found")

// loopRunStartStamp is the server's run-start callback (ensureLoopVersion
// and the LastRunAt stamp) restated for the store package.
func loopRunStartStamp(loopID string, now time.Time, captured *domain.LoopVersion, observe func(*domain.Bootstrap)) func(*domain.Bootstrap) error {
	return func(data *domain.Bootstrap) error {
		if observe != nil {
			observe(data)
		}
		var item *domain.Loop
		for index := range data.Loops {
			if data.Loops[index].ID == loopID {
				item = &data.Loops[index]
				break
			}
		}
		if item == nil {
			return errMissing
		}
		versions := []domain.LoopVersion{}
		for _, version := range data.LoopVersions {
			if version.LoopID == loopID {
				versions = append(versions, version)
			}
		}
		slices.SortFunc(versions, func(a, b domain.LoopVersion) int { return b.Version - a.Version })
		var version domain.LoopVersion
		switch {
		case len(versions) > 0:
			version = versions[0]
		case item.Status == "draft":
		default:
			at := item.CreatedAt
			if item.PublishedAt != nil {
				at = *item.PublishedAt
			}
			by := item.Creator
			for _, user := range data.Users {
				if user.ID == item.Creator.ID {
					by = user
				}
			}
			version = domain.LoopVersion{ID: fmt.Sprintf("%s_v%d", item.ID, 1), LoopID: item.ID, Version: 1, PublishedAt: at, PublishedBy: by,
				ChangeSummary: []string{"published"}, Definition: domain.LoopDefinition{Name: item.Name, Description: item.Description,
					TriggerType: item.TriggerType, TriggerConfig: item.TriggerConfig, Instructions: item.Instructions,
					InstructionsData: item.InstructionsData, ConnectorIDs: slices.Clone(item.ConnectorIDs), WebSearch: item.WebSearch}}
			data.LoopVersions = append(data.LoopVersions, version)
			item.Version, item.VersionID = version.Version, version.ID
		}
		*captured = version
		item.LastRunAt = &now
		return nil
	}
}

type loopRunStartOwner struct {
	mu     sync.Mutex
	closes []func()
	closed bool
}

type loopStampState struct {
	loops    []domain.Loop
	versions []domain.LoopVersion
	root     map[string]json.RawMessage
	shapes   map[string]string
	search   []string
}

func captureLoopStampState(t *testing.T, f scaleFixture, workspace string) loopStampState {
	t.Helper()
	var out loopStampState
	rows, err := f.db.QueryContext(t.Context(), `SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('loops','loopVersions') ORDER BY field,collection_order,record_key`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var field, key string
		var raw []byte
		if err := rows.Scan(&field, &key, &raw); err != nil {
			t.Fatal(err)
		}
		if field == "loops" {
			var record domain.Loop
			if err := json.Unmarshal(raw, &record); err != nil || record.ID != key {
				t.Fatalf("invalid loop %s: %v", key, err)
			}
			out.loops = append(out.loops, record)
		} else {
			var record domain.LoopVersion
			if err := json.Unmarshal(raw, &record); err != nil || record.ID != key {
				t.Fatalf("invalid loop version %s: %v", key, err)
			}
			out.versions = append(out.versions, record)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &out.root); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.root[metadataCollectionsKey], &out.shapes); err != nil {
		t.Fatal(err)
	}
	delete(out.root, metadataCollectionsKey)
	for field, target := range map[string]any{"loops": &out.loops, "loopVersions": &out.versions} {
		if inline := out.root[field]; len(inline) != 0 && string(inline) != "null" && string(inline) != "[]" {
			if err := json.Unmarshal(inline, target); err != nil {
				t.Fatal(err)
			}
		}
		delete(out.root, field)
	}
	search, err := f.db.QueryContext(t.Context(), `SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='loops' ORDER BY record_key`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer search.Close()
	for search.Next() {
		var content string
		if err := search.Scan(&content); err != nil {
			t.Fatal(err)
		}
		out.search = append(out.search, content)
	}
	if err := search.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func loopStampJournal(t *testing.T, repo *SQLiteStore, workspaceID, cursor string) CommittedPage {
	t.Helper()
	if cursor == "" {
		var err error
		cursor, err = repo.RecordJournalHead(t.Context(), workspaceID)
		if err != nil {
			t.Fatal(err)
		}
	}
	page, err := repo.ReadCommittedChanges(t.Context(), workspaceID, cursor, 10, MetadataRecordPageMaxBytes)
	if err != nil || page.ResyncRequired || page.HasMore || page.AuthzEpoch == "" {
		t.Fatalf("loop stamp journal unavailable: resync=%t more=%t error=%v", page.ResyncRequired, page.HasMore, err)
	}
	return page
}

func checkLoopStamp(t *testing.T, f scaleFixture, target string, now time.Time, prior loopStampState, journal CommittedPage, hooks []domain.DomainEvent, live []domain.RealtimeEvent, version domain.LoopVersion, want string, refused bool, captured *domain.Loop) {
	t.Helper()
	after := captureLoopStampState(t, f, f.data.Workspace.URLKey)
	page := loopStampJournal(t, f.SQLiteStore, f.data.Workspace.ID, journal.Head)
	if refused {
		if !reflect.DeepEqual(prior, after) || !reflect.DeepEqual(journal, page) || len(hooks)+len(live) != 0 {
			t.Fatal("refused stamp changed persisted rows, journal, or publications")
		}
		return
	}
	if version.ID != want || page.AuthzEpoch != journal.AuthzEpoch || len(page.Transactions) != 1 || page.Head == journal.Head || len(hooks) != 1 || len(live) != 1 {
		t.Fatalf("stamp version=%q want=%q, transactions=%d, publications=%d/%d", version.ID, want, len(page.Transactions), len(hooks), len(live))
	}
	hook := hooks[0]
	if hook.Type != "loop.run_started" || hook.AggregateID != target || live[0].ID != hook.ID || live[0].Type != hook.Type || live[0].AggregateID != target || string(hook.Snapshot) != string(live[0].Payload) {
		t.Fatal("run-start publication did not identify the stamped loop")
	}
	seq, err := f.RecordJournalEventSeq(t.Context(), hook.ID)
	if err != nil || seq != page.Head || seq != page.Next || seq != page.Transactions[0].Seq {
		t.Fatalf("run-start event did not advance the cursor: %s %v", seq, err)
	}
	events, err := f.Events(t.Context(), target)
	if err != nil || !slices.ContainsFunc(events, func(event domain.DomainEvent) bool {
		return event.ID == hook.ID && event.Type == hook.Type && event.AggregateID == target && string(event.Payload) == string(hook.Payload)
	}) {
		t.Fatal("run-start publication does not match its persisted event", err)
	}
	index := slices.IndexFunc(prior.loops, func(item domain.Loop) bool { return item.ID == target })
	if index < 0 {
		t.Fatal("loop stamp fixture is missing the target")
	}
	loop := &prior.loops[index]
	loop.LastRunAt = &now
	if want != "" && !slices.ContainsFunc(prior.versions, func(item domain.LoopVersion) bool { return item.ID == want && item.LoopID == target }) {
		loop.VersionID, loop.Version = want, 1
		if captured == nil {
			captured = loop
		}
		if version.Version != 1 || version.LoopID != target || version.Definition.Instructions != captured.Instructions || version.Definition.Name != captured.Name {
			t.Fatal("the appended v1 did not snapshot the stamped loop")
		}
		// Callback-owned generic values and SQL-decoded values use different Go number types.
		raw, err := json.Marshal(version)
		if err != nil {
			t.Fatal(err)
		}
		var saved domain.LoopVersion
		if err := json.Unmarshal(raw, &saved); err != nil {
			t.Fatal(err)
		}
		prior.versions = append(prior.versions, saved)
		prior.shapes["loopVersions"] = "array"
		if slices.ContainsFunc(prior.versions[:len(prior.versions)-1], func(item domain.LoopVersion) bool { return item.ID == want }) {
			delete(prior.shapes, "loopVersions")
		}
	}
	if root, shapes, search := reflect.DeepEqual(prior.root, after.root), reflect.DeepEqual(prior.shapes, after.shapes), reflect.DeepEqual(prior.search, after.search); !root || !shapes || !search {
		t.Fatalf("loop stamp changed workspace root, collection shapes, or search documents: root=%t shapes=%t search=%t", root, shapes, search)
	}
	if !slices.EqualFunc(prior.loops, after.loops, func(a, b domain.Loop) bool { return reflect.DeepEqual(a, b) }) {
		t.Fatal("loop stamp changed loop fields or loop order")
	}
	if !slices.EqualFunc(prior.versions, after.versions, func(a, b domain.LoopVersion) bool { return reflect.DeepEqual(a, b) }) {
		t.Fatalf("loop stamp changed version fields or order: got %d versions, want %d", len(after.versions), len(prior.versions))
	}
}

func (o *loopRunStartOwner) context(ctx context.Context) context.Context {
	return WithMetadataOutputOwner(ctx, func(close func()) bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.closed {
			return false
		}
		o.closes = append(o.closes, close)
		return true
	})
}

func (o *loopRunStartOwner) Close() {
	o.mu.Lock()
	closes := o.closes
	o.closes, o.closed = nil, true
	o.mu.Unlock()
	for _, close := range closes {
		close()
	}
}

func TestLoopRunStampOutcomes(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	workspace := f.data.Workspace.URLKey
	prefix := idgen.New("sw261-")
	target, other := prefix+"target", prefix+"other"
	at := time.Date(2026, 11, 16, 1, 2, 3, 0, time.UTC)
	now := time.Date(2026, 11, 17, 4, 5, 6, 7, time.UTC)
	base := func(id string) domain.Loop {
		return domain.Loop{ID: id, Name: "Loop " + id, Status: "published", Enabled: true, TriggerType: "schedule",
			TriggerConfig: map[string]any{"unit": "day", "interval": 1}, Instructions: "Reply.", Creator: f.data.Viewer,
			InstructionsData: map[string]any{"native": int64(9007199254740993)}, ConnectorIDs: []string{"c"}, CreatedAt: at, PublishedAt: &at}
	}
	body := strings.Repeat("retained immutable version body ", 6000)
	cases := []struct {
		name    string
		seed    func(*domain.Bootstrap)
		want    string
		wantErr error
		maxWork int
		mutate  func(*domain.Bootstrap)
	}{
		{name: "create-v1", want: target + "_v1"},
		{name: "current-version-ties", want: target + "-seven-b", maxWork: 4 << 20, seed: func(data *domain.Bootstrap) {
			for index := range 40 {
				data.LoopVersions = append(data.LoopVersions, domain.LoopVersion{ID: fmt.Sprintf("%s-old-%02d", target, index), LoopID: target, Version: index + 1,
					Definition: domain.LoopDefinition{Instructions: body}})
			}
			data.LoopVersions = append(data.LoopVersions,
				domain.LoopVersion{ID: target + "-seven-a", LoopID: target, Version: 70, Definition: domain.LoopDefinition{Instructions: body}},
				domain.LoopVersion{ID: other + "_v1", LoopID: other, Version: 99},
				domain.LoopVersion{ID: target + "-seven-b", LoopID: target, Version: 70, Definition: domain.LoopDefinition{Instructions: body}})
		}},
		{name: "draft-without-version", want: "", seed: func(data *domain.Bootstrap) { data.Loops[1].Status = "draft" }},
		{name: "missing-loop", wantErr: errMissing, seed: func(data *domain.Bootstrap) { data.Loops = data.Loops[:1] }},
		{name: "duplicate-loop-occurrences", want: target + "_v1", seed: func(data *domain.Bootstrap) {
			second := base(target)
			second.Name = "second occurrence"
			data.Loops = append(data.Loops, second)
		}},
		{name: "v1-id-collision", want: target + "_v1", seed: func(data *domain.Bootstrap) {
			data.LoopVersions = []domain.LoopVersion{{ID: target + "_v1", LoopID: other, Version: 3}}
		}},
		{name: "large-loop-v1", want: target + "_v1", seed: func(data *domain.Bootstrap) {
			data.Loops[1].Instructions = strings.Repeat("legal large instructions <&> ", 9500)
		}},
		{name: "empty-collection-v1", want: target + "_v1", seed: func(data *domain.Bootstrap) {
			data.Loops = data.Loops[1:]
		}},
		{name: "callback-outside-closure", wantErr: ErrBoundedMetadataCoverage, mutate: func(data *domain.Bootstrap) { data.Loops[0].Name = "renamed" }},
	}
	reset := func(seed func(*domain.Bootstrap)) {
		t.Helper()
		ctx := WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "loops", "loopVersions")
		if err := f.MutateWorkspace(ctx, workspace, "scale_p21.sw261_reset", "", nil, func(data *domain.Bootstrap) error {
			data.Loops = []domain.Loop{base(other), base(target)}
			data.Loops[0].Instructions = strings.Repeat("unrelated loop body ", 20000)
			data.LoopVersions = nil
			if seed != nil {
				seed(data)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, spec := range cases {
		for _, reload := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reload=%t", spec.name, reload), func(t *testing.T) {
				if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				reset(spec.seed)
				source := f.SQLiteStore
				if reload {
					var err error
					source, err = OpenDatabaseContext(t.Context(), config)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = source.Close() })
				}
				prior := captureLoopStampState(t, f, workspace)
				journal := loopStampJournal(t, source, f.data.Workspace.ID, "")
				var hooks []domain.DomainEvent
				var live []domain.RealtimeEvent
				source.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
				source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { live = append(live, event) })
				owner := &loopRunStartOwner{}
				var version domain.LoopVersion
				peak, decodes := 0, source.WorkspaceMetadataDecodes()
				stamp := loopRunStartStamp(target, now, &version, func(data *domain.Bootstrap) {
					if len(data.Users) != 0 || len(data.Documents) != 0 {
						t.Error("the run-start callback received unlisted metadata")
					}
					peak = source.MetadataWorkUsedForTesting()
					if spec.mutate != nil {
						spec.mutate(data)
					}
				})
				err := source.MutateLoopRunStart(owner.context(t.Context()), workspace, target, map[string]any{"runId": "run", "trigger": "manual"}, stamp)
				source.SetWebhookSink(nil)
				source.SetRealtimeSink(nil)
				if source.MetadataWorkUsedForTesting() == 0 && err == nil {
					t.Error("the stamp's inputs were released before the output owner closed")
				}
				owner.Close()
				if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != decodes || spec.maxWork > 0 && peak > spec.maxWork {
					t.Fatalf("run-start work leaked, decoded the workspace, or exceeded its budget: peak=%d", peak)
				}
				if !errors.Is(err, spec.wantErr) {
					t.Fatalf("stamp error %v, want %v", err, spec.wantErr)
				}
				checkLoopStamp(t, f, target, now, prior, journal, hooks, live, version, spec.want, spec.wantErr != nil, nil)
			})
		}
	}
}

// The stamp selects the versions current in its own transaction, not those
// of the installed generation the start read pinned earlier.
func TestLoopRunStampReadsCurrentVersions(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	loop := domain.Loop{ID: "sw261-race", Status: "published", Enabled: true, Instructions: "Reply."}
	write := func(versions ...domain.LoopVersion) {
		t.Helper()
		ctx := WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "loops", "loopVersions")
		if err := f.MutateWorkspace(ctx, workspace, "scale_p21.sw261_publish", "", nil, func(data *domain.Bootstrap) error {
			data.Loops, data.LoopVersions = []domain.Loop{loop}, versions
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
			t.Fatal(err)
		}
	}
	for _, initial := range [][]domain.LoopVersion{nil, {{ID: "sw261-race_v1", LoopID: loop.ID, Version: 1}}} {
		write(initial...)
		read, found, err := view.BeginLoopRunStartRead(t.Context(), workspace, loop.ID)
		if err != nil || !found || len(read.Data.Loops) != 1 {
			t.Fatal("start read failed", found, err)
		}
		write(domain.LoopVersion{ID: "sw261-race_v1", LoopID: loop.ID, Version: 1}, domain.LoopVersion{ID: "sw261-race_v2", LoopID: loop.ID, Version: 2})
		ctx, err := read.MutationContext(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var version domain.LoopVersion
		if err := view.MutateLoopRunStart(ctx, workspace, loop.ID, nil, loopRunStartStamp(loop.ID, time.Now().UTC(), &version, nil)); err != nil {
			t.Fatal(err)
		}
		read.Close()
		if version.ID != "sw261-race_v2" || view.metadataResidency.work.used != 0 {
			t.Fatal("the stamp used the start read's versions or kept its work", version.ID, view.metadataResidency.work.used)
		}
		data, _ := f.WorkspaceMetadataFields(workspace, "loopVersions")
		if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		data, _ = f.WorkspaceMetadataFields(workspace, "loopVersions")
		if len(data.LoopVersions) != 2 {
			t.Fatal("the stamp appended a v1 next to a concurrently published version", data.LoopVersions)
		}
	}
}

func TestLoopRunStartReadLifetimes(t *testing.T) {
	wide := strings.Repeat("captured instructions ", 40000)
	at := time.Date(2026, 11, 16, 1, 2, 3, 0, time.UTC)
	data := domain.Bootstrap{
		Workspace:         domain.Workspace{ID: "workspace-id", URLKey: "physical", Name: strings.Repeat("unrelated ", 1000)},
		WorkspaceSettings: domain.WorkspaceSettings{FeatureFlags: map[string]bool{"loops": true, "other": false}, AgentInstructions: wide},
		Loops: []domain.Loop{
			{ID: "other", Instructions: wide},
			{ID: "target", Name: "First", Status: "published", Enabled: true, Instructions: wide, TriggerConfig: map[string]any{"interval": int(3), "native": int64(9007199254740993)}, CreatedAt: at, NextRunAt: &at},
			{ID: "target", Name: "Second", Instructions: "not captured"},
		},
		Projects: []domain.Project{{ID: "project", Name: "Project <&>", Description: wide}, {ID: "project", Name: "Duplicate"}},
		Teams:    []domain.Team{{ID: "team", Name: "Team", Key: "TM"}},
		Cycles:   []domain.Cycle{{ID: "cycle", Number: 7, Name: "", TeamID: "team"}},
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": data})
	view.lastWorkspaceKey = "physical"
	for _, key := range []string{"physical", ""} {
		read, found, err := view.BeginLoopRunStartRead(t.Context(), key, "target")
		if err != nil || !found {
			t.Fatal("start read failed", key, found, err)
		}
		if read.Data.Workspace.URLKey != "physical" || read.Data.Workspace.Name != "" || !reflect.DeepEqual(read.Data.WorkspaceSettings, domain.WorkspaceSettings{FeatureFlags: data.WorkspaceSettings.FeatureFlags}) {
			t.Fatal("workspace inputs changed", read.Data.Workspace, read.Data.WorkspaceSettings)
		}
		if len(read.Data.Loops) != 1 || !reflect.DeepEqual(read.Data.Loops[0], data.Loops[1]) {
			t.Fatal("first native loop occurrence not captured whole", read.Data.Loops)
		}
		for _, entity := range []struct{ kind, id string }{{"project", "project"}, {"team", "team"}, {"cycle", "cycle"}, {"release", "missing"}, {"issue", "ignored"}, {"", ""}} {
			if err := read.LoadEntity(t.Context(), entity.kind, entity.id); err != nil {
				t.Fatal(entity, err)
			}
		}
		if len(read.Data.Projects) != 1 || read.Data.Projects[0].Name != "Project <&>" || read.Data.Projects[0].Description != "" ||
			len(read.Data.Teams) != 1 || read.Data.Teams[0].Key != "" || read.Data.Teams[0].Name != "Team" ||
			len(read.Data.Cycles) != 1 || read.Data.Cycles[0].Number != 7 || read.Data.Cycles[0].TeamID != "" || len(read.Data.Releases) != 0 {
			t.Fatal("entity label inputs changed", read.Data.Projects, read.Data.Teams, read.Data.Cycles)
		}
		if view.WorkspaceMetadataDecodes() != 0 || view.metadataResidency.work.used == 0 {
			t.Fatal("start read decoded complete metadata or is unowned")
		}
		var leases []func()
		var wait sync.WaitGroup
		var mu sync.Mutex
		for range 8 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				release, err := read.ExecutionLease()
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				leases = append(leases, release)
				mu.Unlock()
			}()
		}
		wait.Wait()
		loop := read.Data.Loops[0]
		read.Close()
		read.Close()
		if _, err := read.ExecutionLease(); !errors.Is(err, errMetadataLogicalClosed) {
			t.Fatal("late execution lease after close", err)
		}
		if _, err := read.MutationContext(t.Context()); !errors.Is(err, errMetadataLogicalClosed) {
			t.Fatal("mutation context after close", err)
		}
		if err := read.LoadEntity(t.Context(), "project", "project"); !errors.Is(err, errMetadataLogicalClosed) {
			t.Fatal("entity read after close", err)
		}
		if view.metadataResidency.work.used == 0 || loop.Instructions != wide {
			t.Fatal("captured loop lost its allowance while an execution lease is held")
		}
		for index, release := range leases {
			wait.Add(1)
			go func() {
				defer wait.Done()
				release()
				release()
			}()
			if index == len(leases)-1 {
				wait.Wait()
			}
		}
		if used := view.metadataResidency.work.used; used != 0 || !reflect.DeepEqual(read.Data, domain.Bootstrap{}) {
			t.Fatal("final lease did not release the start read", used)
		}
	}
	read, found, err := view.BeginLoopRunStartRead(t.Context(), "physical", "absent")
	if err != nil || !found || len(read.Data.Loops) != 0 {
		t.Fatal("missing loop changed", found, err)
	}
	read.Close()
	for _, key := range []string{"logical", "missing"} {
		if _, found, err := view.BeginLoopRunStartRead(t.Context(), key, "target"); err != nil || found {
			t.Fatal("physical/missing workspace selection changed", key, found, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := view.BeginLoopRunStartRead(ctx, "physical", "target"); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation not propagated", err)
	}
	oldLimit := view.metadataResidency.work.limit
	for _, limit := range []int{1, 200 << 10} {
		view.metadataResidency.work.limit = limit
		if _, _, err := view.BeginLoopRunStartRead(t.Context(), "physical", "target"); !errors.Is(err, ErrMetadataWorkBudget) {
			t.Fatal("start read exceeded its quota", limit, err)
		}
		if view.metadataResidency.work.used != 0 {
			t.Fatal("failed start read leaked quota", limit)
		}
	}
	view.metadataResidency.work.limit = oldLimit
	if view.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("start reads decoded complete metadata")
	}
}
