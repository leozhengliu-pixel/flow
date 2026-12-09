package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// reassign writes the document's issue team on a different replica.
func (f scaleIssueUpdateFixture) reassign(t *testing.T, writer *store.SQLiteStore, team string) {
	t.Helper()
	at := time.Date(2026, 1, 4, 5, 6, 7, 0, time.UTC)
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.sw441_conflict", "", nil, func(data *domain.Bootstrap) error {
		for index := range data.Documents {
			if document := &data.Documents[index]; document.ID == "sw440-doc" {
				document.IssueTeamID, document.UpdatedAt = team, at
				return nil
			}
		}
		return errors.New("conflict document missing")
	}); err != nil {
		t.Fatal(err)
	}
}

// triageLeftoversRun is scaleIssueUpdateFixture.run with another server's write
// between the reset (which installs the bounded views' images) and the call,
// before any publication is captured. With fresh, the installed image must
// equal the SQL reload.
func (f scaleIssueUpdateFixture) triageLeftoversRun(t *testing.T, source string, peer func(*testing.T), call func(*server) *httptest.ResponseRecorder, fresh bool) (scaleIssueUpdateOutcome, time.Time) {
	t.Helper()
	started := time.Now().UTC()
	service := f.reset(t, source)
	peer(t)
	got := scaleIssueUpdateOutcome{}
	var mu sync.Mutex
	service.store.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		mu.Lock()
		defer mu.Unlock()
		got.Webhooks = append(got.Webhooks, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
			"payload": event.Payload, "previousValues": event.PreviousValues, "snapshot": event.Snapshot,
		}))
	})
	realtime := func(_ string, event domain.RealtimeEvent) {
		mu.Lock()
		defer mu.Unlock()
		got.Realtime = append(got.Realtime, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
			"clientId": event.ClientID, "payload": event.Payload,
		}))
	}
	service.store.SetRealtimeSink(realtime)
	f.repository.SetRealtimeSink(realtime)
	prior := map[any]bool{}
	for _, event := range f.events(t) {
		prior[event[0]] = true
	}
	if w := call(service); w != nil {
		got.Code, got.Body = w.Code, json.RawMessage(w.Body.String())
	}
	service.store.SetWebhookSink(nil)
	service.store.SetRealtimeSink(nil)
	f.repository.SetRealtimeSink(nil)
	got.State = f.state(t)
	var events [][]any
	for _, event := range got.State.Events {
		if !prior[event[0]] {
			events = append(events, event[1:])
		}
	}
	got.State.Events = events
	if service.store.BoundedMetadataEnabled() && (service.store.WorkspaceMetadataDecodes() != 0 || service.store.MetadataWorkUsedForTesting() != 0) {
		t.Fatalf("%s: bounded generation decoded full metadata (%d) or retained work (%d)", source,
			service.store.WorkspaceMetadataDecodes(), service.store.MetadataWorkUsedForTesting())
	}
	got.Installed = f.installed(t, service.store)
	got.Reloaded = f.reloaded(t)
	nul := strings.NewReplacer(`\u0000`, "")
	if installed, reloaded := nul.Replace(string(got.Installed)), nul.Replace(string(got.Reloaded)); fresh && installed != reloaded {
		t.Fatalf("%s: installed image differs from the SQL reload: %s", source, policyFirstDifference(installed, reloaded))
	}
	return got, started
}

func (f scaleIssueUpdateFixture) checkTriagePeerOutcomes(t *testing.T, peer func(*testing.T), call func(*server) *httptest.ResponseRecorder, fresh bool, check func(*testing.T, scaleIssueUpdateOutcome, time.Time)) {
	t.Helper()
	for _, source := range []string{"warm", "reloaded"} {
		t.Run(source, func(t *testing.T) {
			var head int64
			got, started := f.triageLeftoversRun(t, source, func(t *testing.T) {
				peer(t)
				head = issueGoldenHead(t, f.repository, f.data.Workspace.URLKey)
			}, call, fresh)
			if got.Code != http.StatusOK {
				t.Fatalf("generation status %d: %.300s", got.Code, got.Body)
			}
			f.checkIssueGoldenEvents(t, head, got, "issue.suggestions_generated")
			check(t, got, started)
		})
	}
}

// A peer reassigns a document outside of the generation's write scope.
// Only that document can differ between the installed image and the SQL reload.
func TestTriageUntouchedPeerWriteSurvivesReload(t *testing.T) {
	f, ids := triageWriterBudgetSetup(t, 100)
	f.scaleTriageWriterFixture.prepare = f.prepare(scaleIssueUpdateCase{issue: f.triage.ID})
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	peer := func(t *testing.T) {
		other, err := store.OpenDatabase(f.reader.config)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		f.reassign(t, other, "sw440-plain")
	}
	f.checkTriagePeerOutcomes(t, peer, f.triageWriterBudgetGenerate(t, ids), false, func(t *testing.T, got scaleIssueUpdateOutcome, _ time.Time) {
		// The SQL rows strip NUL while the warm image can retain it.
		nul := strings.NewReplacer(`\u0000`, "")
		image, reload := nul.Replace(string(got.Installed)), nul.Replace(string(got.Reloaded))
		type installedRows struct {
			Documents   []domain.Document
			Suggestions []domain.IssueSuggestion
		}
		var installed, reloaded installedRows
		if err := json.Unmarshal([]byte(image), &installed); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(reload), &reloaded); err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(reloaded.Documents, func(doc domain.Document) bool { return doc.ID == "sw440-doc" })
		if index < 0 || index >= len(installed.Documents) || installed.Documents[index].ID != "sw440-doc" {
			t.Fatal("peer document did not keep its position")
		}
		row := reloaded.Documents[index]
		if row.IssueID != "sw400-bulk-0000" || row.IssueTeamID != "sw440-plain" || !row.UpdatedAt.Equal(time.Date(2026, 1, 4, 5, 6, 7, 0, time.UTC)) {
			t.Fatal("SQL reload lost the document's peer update")
		}
		if image != reload {
			prior := &installed.Documents[index]
			if prior.IssueTeamID != triageBatchTeam || !prior.UpdatedAt.Equal(time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)) {
				t.Fatal("installed document kept neither its seeded version nor the peer version")
			}
			prior.IssueTeamID, prior.UpdatedAt = row.IssueTeamID, row.UpdatedAt
			if !reflect.DeepEqual(installed, reloaded) {
				t.Fatal("installed rows differ from the SQL reload beyond the peer document update")
			}
		}
	})
}

// existing is the number of other issues' suggestions the triage suggestion reads
// workspace holds; a measurement run sets FLOW_SW461_EXISTING.
func triageLeftoversExisting(t *testing.T) int {
	if raw := os.Getenv("FLOW_SW461_EXISTING"); raw != "" {
		count, err := strconv.Atoi(raw)
		if err != nil || count < 0 {
			t.Fatalf("FLOW_SW461_EXISTING=%q", raw)
		}
		return count
	}
	return 20000
}

// suggestions adds existing suggestions to the triage writer budget baseline: a
// dismissed suggestion of every tenth scoped issue first (generation moves it
// behind the regenerated ones), then existing suggestions of two issues outside
// the scope, active and dismissed, of the size real generations store.
func triageLeftoversSuggestions(data *domain.Bootstrap, ids []string, existing int) ([]domain.IssueSuggestion, error) {
	at := time.Date(2026, 1, 5, 6, 7, 8, 0, time.UTC)
	scoped := map[string]bool{}
	suggestions := make([]domain.IssueSuggestion, 0, (len(ids)+9)/10+existing+len(data.IssueSuggestions))
	for index, id := range ids {
		scoped[id] = true
		if index%10 == 0 {
			suggestions = append(suggestions, domain.IssueSuggestion{ID: fmt.Sprintf("sw461-dismissed-%04d", index), IssueID: id, Type: "label", State: "dismissed",
				SuggestedLabelID: "sw461-label", StateChangedAt: at, CreatedAt: at, UpdatedAt: at,
				Metadata: map[string]any{"rank": 1, "reasons": []string{"Dismissed earlier"}, "score": 0.5}})
		}
	}
	var others []string
	for _, issue := range data.Issues {
		if !scoped[issue.ID] && len(others) < 2 {
			others = append(others, issue.ID)
		}
	}
	if len(others) != 2 {
		return nil, fmt.Errorf("sw461 needs two issues outside the scope, found %v", others)
	}
	for index := range existing {
		state := "active"
		if index%4 == 3 {
			state = "dismissed"
		}
		suggestions = append(suggestions, domain.IssueSuggestion{ID: fmt.Sprintf("sw461-existing-%06d", index), IssueID: others[index%2], Type: "relatedIssue", State: state,
			SuggestedIssueID: fmt.Sprintf("sw400-bulk-%04d", index%len(ids)), StateChangedAt: at, CreatedAt: at, UpdatedAt: at,
			Metadata: map[string]any{"rank": index%5 + 1, "reasons": []string{"Similar title", fmt.Sprintf("Shares %d words", index%7+2)}, "score": 0.25 + float64(index%50)/100}})
	}
	return append(suggestions, uniqueTriageSuggestions(data.IssueSuggestions)...), nil
}

// Repeated IDs keep the field inline. Keep the first occurrence so the
// seeded list is one canonical row per suggestion.
func uniqueTriageSuggestions(list []domain.IssueSuggestion) []domain.IssueSuggestion {
	seen := map[string]bool{}
	unique := make([]domain.IssueSuggestion, 0, len(list))
	for _, item := range list {
		if !seen[item.ID] {
			seen[item.ID] = true
			unique = append(unique, item)
		}
	}
	return unique
}

func triageLeftoversSeed(t *testing.T, f *scaleIssueUpdateFixture, ids []string, existing int) {
	t.Helper()
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p21.sw461_suggestions", "", nil, func(data *domain.Bootstrap) error {
		data.IssueSuggestions = uniqueTriageSuggestions(data.IssueSuggestions)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	full, ok := f.repository.BootstrapFor(workspace)
	if !ok {
		t.Fatal("workspace missing")
	}
	suggestions, err := triageLeftoversSuggestions(&full, ids, existing)
	if err != nil {
		t.Fatal(err)
	}

	// Seed the exact order cheaply. The requests still have to persist and
	// publish the full reorder through the production writers.
	f.reader.query(t, `SELECT 1 FROM workspace_states WHERE workspace_key=?`, workspace).Close()
	dialect := f.reader.config.Driver
	if dialect == "postgresql" {
		dialect = "postgres"
	}
	db := scaleDB{DB: f.reader.reader, driver: dialect}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, db.rebind(`DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='issueSuggestions'`), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := result.RowsAffected(); err != nil || count != int64(len(full.IssueSuggestions)) {
		t.Fatalf("suggestion seed is not record-backed: deleted %d of %d rows: %v", count, len(full.IssueSuggestions), err)
	}
	const batchSize = 200
	for start := 0; start < len(suggestions); start += batchSize {
		batch := suggestions[start:min(start+batchSize, len(suggestions))]
		args := make([]any, 0, 4*len(batch))
		for index, item := range batch {
			raw, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			args = append(args, workspace, item.ID, start+index, store.StripJSONNUL(raw))
		}
		query := `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES ` +
			strings.Repeat(`(?,'issueSuggestions',?,?,?),`, len(batch)-1) + `(?,'issueSuggestions',?,?,?)`
		if _, err := tx.ExecContext(ctx, db.rebind(query), args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.ReloadWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	full, ok = f.repository.BootstrapFor(workspace)
	if !ok || len(full.IssueSuggestions) != len(suggestions) {
		t.Fatalf("suggestion seed reloaded %d of %d rows", len(full.IssueSuggestions), len(suggestions))
	}
}

// Regenerating suggestions moves the retained dismissals to the end of the
// existing rows, preserving the order of untouched suggestions. Keep the
// warm and SQL-reloaded workloads separate for the CI planner.
func TestTriageSuggestionListReorderGolden(t *testing.T) {
	reorder(t, false, "warm")
}

func TestTriageSuggestionListReorderReloadedGolden(t *testing.T) {
	reorder(t, false, "reloaded")
}

func TestTriageSuggestionListReorderBulkGolden(t *testing.T) {
	reorder(t, true, "warm")
}

func TestTriageSuggestionListReorderBulkReloadedGolden(t *testing.T) {
	reorder(t, true, "reloaded")
}

func reorder(t *testing.T, bulk bool, source string) {
	t.Helper()
	f, ids := triageWriterBudgetSetup(t, triageWriterBudgetSize(t))
	existing := triageLeftoversExisting(t)
	measure := os.Getenv("FLOW_SW461_MEASURE") != ""
	scope := ids[:1]
	if bulk {
		scope = ids
	}
	t.Run(fmt.Sprintf("scope-%d", len(scope)), func(t *testing.T) {
		began := time.Now()
		triageLeftoversSeed(t, &f, ids, existing)
		t.Logf("suggestion seed took %s", time.Since(began))
		f.prepareTriageReset(t, f.prepare(scaleIssueUpdateCase{issue: f.triage.ID}))
		generate := f.triageWriterBudgetGenerate(t, scope)
		peak := 0
		call := func(service *server) *httptest.ResponseRecorder {
			if measure && os.Getenv("FLOW_SW461_MEASURE") != "budget" {
				restore := service.store.SetMetadataWorkLimitForTesting(1 << 40)
				defer restore()
			}
			service.store.MetadataWorkPeakForTesting()
			w := generate(service)
			peak = max(peak, service.store.MetadataWorkPeakForTesting())
			return w
		}
		var head int64
		got, _ := f.triageLeftoversRun(t, source, func(t *testing.T) {
			head = issueGoldenHead(t, f.repository, f.data.Workspace.URLKey)
		}, call, true)
		t.Logf("%d existing suggestions, %d scoped issues: %s peak work %.1f MB", existing, len(scope), source, float64(peak)/(1<<20))
		if measure {
			t.Logf("status %d", got.Code)
			return
		}
		if got.Code != http.StatusOK || peak > 256<<20 {
			t.Fatalf("generation status %d, peak %d bytes: %.300s", got.Code, peak, got.Body)
		}
		f.checkIssueGoldenEvents(t, head, got, "issue.suggestions_generated")
		var results []struct{ ID string }
		if err := json.Unmarshal(got.Body, &results); err != nil {
			t.Fatal(err)
		}
		regenerated := make(map[string]bool, len(results))
		for _, issue := range results {
			regenerated[issue.ID] = true
		}
		if !regenerated[ids[0]] {
			t.Fatal("the first scoped issue was not regenerated")
		}
		// The request also names issues that cannot be regenerated. Their
		// dismissals remain in the original order ahead of the untouched rows.
		dismissals := make(map[string]bool, (len(ids)+9)/10)
		var remaining []string
		for i := 0; i < len(ids); i += 10 {
			key := fmt.Sprintf("sw461-dismissed-%04d", i)
			dismissals[key] = regenerated[ids[i]]
			if !regenerated[ids[i]] {
				remaining = append(remaining, key)
			}
		}
		if bulk && len(ids) == 1000 && len(remaining) != 34 {
			t.Fatalf("bulk scope left %d dismissals ahead of the untouched rows, want 34", len(remaining))
		}
		kept := 0
		for index, row := range got.State.Suggestions {
			key := row[0].(string)
			if moved, ok := dismissals[key]; ok {
				if !strings.Contains(row[2].(string), `"state":"dismissed"`) || (moved && index < len(remaining)+existing) ||
					(!moved && (index >= len(remaining) || remaining[index] != key)) || scaleTeamMoveInt(t, row[1]) != int64(index) {
					t.Fatalf("dismissal %s at row %d (ordinal %v), regenerated=%t", key, index, row[1], moved)
				}
				delete(dismissals, key)
			}
			if strings.HasPrefix(key, "sw461-existing-") {
				if index != len(remaining)+kept || scaleTeamMoveInt(t, row[1]) != int64(index) || key != fmt.Sprintf("sw461-existing-%06d", kept) {
					t.Fatalf("untouched suggestion %d persisted as %s at row %d with order %v", kept, key, index, row[1])
				}
				kept++
			}
		}
		if len(dismissals) != 0 || kept != existing {
			t.Fatalf("missing %d dismissals, kept %d of %d untouched suggestions", len(dismissals), kept, existing)
		}
	})
}

// After this server installed its image, another server adds a suggestion in
// front of the list, deletes an existing one and edits another, all of other
// issues. The generation then renumbers the list (dismissed suggestions move
// behind the regenerated ones) over the peer records. The rewrite keeps the
// added row first, preserves the edit and never restores the deleted row.
func TestTriageSuggestionReorderOverPeerRows(t *testing.T) {
	const editedID = "test-edited"
	f, ids := triageWriterBudgetSetup(t, 100)
	workspace := f.data.Workspace.URLKey
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw461_suggestions", "", nil, func(data *domain.Bootstrap) error {
		suggestions, err := triageLeftoversSuggestions(data, ids, 400)
		for i := range suggestions {
			if suggestions[i].ID == fmt.Sprintf("sw461-existing-%06d", 12) {
				suggestions[i].ID = editedID
				break
			}
		}
		data.IssueSuggestions = suggestions
		return err
	}); err != nil {
		t.Fatal(err)
	}
	full, ok := f.repository.BootstrapFor(workspace)
	if !ok {
		t.Fatal("workspace missing")
	}
	var err error
	if f.baseline, err = json.Marshal(full); err != nil {
		t.Fatal(err)
	}
	f.scaleTriageWriterFixture.prepare = f.prepare(scaleIssueUpdateCase{issue: f.triage.ID})
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	at := time.Date(2026, 1, 6, 7, 8, 9, 0, time.UTC)
	peer := func(t *testing.T) {
		other, err := store.OpenDatabase(f.reader.config)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if err := other.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.seed", "", nil, func(data *domain.Bootstrap) error {
			kept := data.IssueSuggestions[:0]
			for _, item := range data.IssueSuggestions {
				switch item.ID {
				case "sw461-existing-000007":
					continue
				case editedID:
					item.State, item.StateChangedAt, item.UpdatedAt = "accepted", at, at
				}
				kept = append(kept, item)
			}
			added := domain.IssueSuggestion{ID: "sw462-added", IssueID: data.IssueSuggestions[len(data.IssueSuggestions)-1].IssueID, Type: "relatedIssue", State: "active", SuggestedIssueID: ids[3],
				StateChangedAt: at, CreatedAt: at, UpdatedAt: at, Metadata: map[string]any{"rank": 1, "reasons": []string{"Added elsewhere"}, "score": 0.5}}
			data.IssueSuggestions = append([]domain.IssueSuggestion{added}, kept...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.checkTriagePeerOutcomes(t, peer, f.triageWriterBudgetGenerate(t, ids), false, func(t *testing.T, got scaleIssueUpdateOutcome, _ time.Time) {
		if rows := got.State.Suggestions; len(rows) == 0 || rows[0][0] != "sw462-added" {
			t.Fatal("peer addition was not stored first")
		}
		found := map[string]bool{}
		for _, row := range got.State.Suggestions {
			key := row[0].(string)
			found[key] = true
			if key == editedID && !strings.Contains(row[2].(string), `"state":"accepted"`) {
				t.Fatal("persisted rows lost the peer edit")
			}
		}
		if !found[editedID] || found["sw461-existing-000007"] || !found["sw461-dismissed-0000"] {
			t.Fatal("persisted suggestions lost the edit or dismissal, or restored the deleted row")
		}
	})
}

// A peer reassigns the same document the generation moves. The retry uses the
// peer row and emits one response and one commit for the batch.
func TestTriageRerunReturnsOneResultPerIssue(t *testing.T) {
	f, ids := triageWriterBudgetSetup(t, 100)
	f.scaleTriageWriterFixture.prepare = attach(f, f.prepare(scaleIssueUpdateCase{issue: f.triage.ID, setup: triageBatchActions(f, func(settings *domain.TriageIntelligenceSettings) {
		settings.TeamAction, settings.LabelAction = "auto", "auto"
	})}))
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	peer := func(t *testing.T) {
		other, err := store.OpenDatabase(f.reader.config)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		f.reassign(t, other, "sw440-plain")
	}
	f.checkTriagePeerOutcomes(t, peer, f.triageWriterBudgetGenerate(t, ids), true, func(t *testing.T, got scaleIssueUpdateOutcome, _ time.Time) {
		var results []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(got.Body, &results); err != nil {
			t.Fatal(err)
		}
		// The scope repeats one ID (triageWriterBudgetSetup), which every
		// attempt lists as often as the scope names it.
		allowed := map[string]int{}
		for _, id := range ids {
			allowed[id]++
		}
		for _, result := range results {
			if allowed[result.ID]--; allowed[result.ID] < 0 {
				t.Fatalf("%s listed more often than the scope names it among %d results", result.ID, len(results))
			}
		}
		for _, row := range got.State.Documents {
			if row[0] != "sw440-doc" {
				continue
			}
			var document domain.Document
			if err := json.Unmarshal([]byte(row[2].(string)), &document); err != nil {
				t.Fatal(err)
			}
			if document.IssueID != triageWriterBudgetMoved || document.IssueTeamID != f.public ||
				!document.UpdatedAt.Equal(time.Date(2026, 1, 4, 5, 6, 7, 0, time.UTC)) {
				t.Fatalf("generation did not move the reassigned document: %s", row[2])
			}
			return
		}
		t.Fatal("document row missing")
	})
}
