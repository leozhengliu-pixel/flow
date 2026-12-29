package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type scaleTriageWriterFixture struct {
	scaleTriageFixture
	reader   *scaleDatabase
	baseline []byte
	// editBaseline adds read-only case inputs to the owned reset image.
	editBaseline func(*domain.Bootstrap)
	// prepare runs after each reset, before publications are captured.
	prepare func(*testing.T)
}

type scaleTriageState struct {
	Issues, Content, Suggestions, Projects, Events [][]any
}

type scaleTriageOutcome struct {
	Code               int
	Body               json.RawMessage
	State              scaleTriageState
	Webhooks, Realtime []json.RawMessage
}

var (
	scaleTriageStamp = regexp.MustCompile(`\d{19}_[0-9a-z]{10}`)
	scaleTriageClock = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
)

func scaleTriageWriterSetup(t *testing.T) scaleTriageWriterFixture {
	t.Helper()
	sw := notificationsSetup(t)
	f := scaleTriageWriterFixture{scaleTriageFixture: scaleTriageSeed(t, sw.policyDifferentialFixture), reader: sw.reader}
	repo, workspace := f.repository, f.data.Workspace.URLKey
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 2, 3, 4, 5, 6, 7, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.triage_writer_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "triage-l-public", Name: "Preview crash", Description: "Marketplace image preview crash", Scope: "workspace"},
			domain.IssueLabel{ID: "triage-l-private", Name: "Private", Scope: f.private})
		for _, extra := range []domain.IssueSuggestion{
			{ID: "triage-s-label-real", Type: "label", SuggestedLabelID: "triage-l-public"},
			{ID: "triage-s-label-private", Type: "label", SuggestedLabelID: "triage-l-private"},
			{ID: "triage-s-related-active", Type: "relatedIssue", SuggestedIssueID: f.visible.ID},
		} {
			extra.IssueID, extra.State, extra.StateChangedAt, extra.CreatedAt, extra.UpdatedAt = f.triage.ID, "active", stamp, stamp, stamp
			extra.Metadata = map[string]any{"rank": 2, "reasons": []string{"seeded"}}
			data.IssueSuggestions = append(data.IssueSuggestions, extra)
		}
		// A later issue's row keeps its position behind the scoped rows.
		data.IssueSuggestions = append(data.IssueSuggestions, domain.IssueSuggestion{
			ID: "triage-s-tail", IssueID: f.visible.ID, Type: "project", State: "active", SuggestedProjectID: "triage-p-public",
			StateChangedAt: stamp, CreatedAt: stamp, UpdatedAt: stamp,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	full, ok := repo.BootstrapFor(workspace)
	if !ok {
		t.Fatal("triage writer fixture workspace missing")
	}
	var err error
	if f.baseline, err = json.Marshal(full); err != nil {
		t.Fatal(err)
	}
	return f
}

// reset restores the fixture, then installs the preimage on a warm or
// SQL-reloaded replica. The seed source itself is available for setup calls.
func (f *scaleTriageWriterFixture) reset(t *testing.T, source string) *server {
	t.Helper()
	repo, workspace := f.repository, f.data.Workspace.URLKey
	var data domain.Bootstrap
	if err := json.Unmarshal(f.baseline, &data); err != nil {
		t.Fatal(err)
	}
	if f.editBaseline != nil {
		f.editBaseline(&data)
	}
	for _, view := range []*store.SQLiteStore{repo, f.probe} {
		view.SetWebhookSink(nil)
		view.SetRealtimeSink(nil)
	}
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	// Reset progress from the restored issue rows just as an import does.
	// The resident reset image omits the persisted histories.
	err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "import.triage_writer_fixture_reset", "", nil, func(next *domain.Bootstrap) error {
		*next = data
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.prepare != nil {
		f.prepare(t)
	}
	switch source {
	case "legacy", "installed":
		return &server{store: repo}
	case "warm":
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
			t.Fatal(err)
		}
		return &server{store: f.probe}
	case "reopened":
		reopened, err := store.OpenDatabaseContext(t.Context(), f.reader.config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		return &server{store: reopened}
	}
	reloaded, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return &server{store: reloaded}
}

func (f *scaleTriageWriterFixture) rows(t *testing.T, query string, arg any) [][]any {
	t.Helper()
	rows := f.reader.query(t, query, arg)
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

// state reads every SQL row the writers own, the complete suggestion list in
// canonical collection order and all domain events.
func (f *scaleTriageWriterFixture) state(t *testing.T) scaleTriageState {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	return scaleTriageState{
		Issues:      f.rows(t, `SELECT id,version,collection_order,data FROM issue_records WHERE workspace_key=? ORDER BY collection_order,id`, workspace),
		Content:     f.rows(t, `SELECT kind,resource_id,created_at,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,created_at,data`, workspace),
		Suggestions: f.rows(t, `SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='issueSuggestions' ORDER BY collection_order,record_key`, workspace),
		Projects:    f.rows(t, `SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' ORDER BY collection_order,record_key`, workspace),
		Events:      f.events(t),
	}
}

func (f *scaleTriageWriterFixture) events(t *testing.T) [][]any {
	t.Helper()
	return f.rows(t, `SELECT id,event_type,aggregate_id,payload,previous_values FROM domain_events WHERE workspace_id=? ORDER BY created_at,id`, f.data.Workspace.ID)
}

// run executes one writer call against source and records the response,
// the complete owned SQL state and every publication.
func (f *scaleTriageWriterFixture) run(t *testing.T, source string, call func(*server) *httptest.ResponseRecorder) (scaleTriageOutcome, time.Time) {
	t.Helper()
	service := f.reset(t, source)
	got := scaleTriageOutcome{}
	var mu sync.Mutex
	service.store.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		mu.Lock()
		defer mu.Unlock()
		got.Webhooks = append(got.Webhooks, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
			"payload": event.Payload, "previousValues": event.PreviousValues, "snapshot": event.Snapshot,
		}))
	})
	service.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		mu.Lock()
		defer mu.Unlock()
		got.Realtime = append(got.Realtime, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
			"clientId": event.ClientID, "payload": event.Payload,
		}))
	})
	prior := map[any]bool{}
	for _, event := range f.events(t) {
		prior[event[0]] = true
	}
	started := time.Now().UTC()
	if w := call(service); w != nil {
		got.Code, got.Body = w.Code, json.RawMessage(w.Body.String())
	}
	service.store.SetWebhookSink(nil)
	service.store.SetRealtimeSink(nil)
	got.State = f.state(t)
	var events [][]any
	for _, event := range got.State.Events {
		if !prior[event[0]] {
			events = append(events, event[1:])
		}
	}
	got.State.Events = events
	if service.store.WorkspaceMetadataDecodes() != 0 || service.store.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("bounded triage writer decoded full metadata or retained work")
	}
	return got, started
}

// normalize replaces only generated stamps (IDs) and clocks read during the
// call; every other byte, order and count is compared.
func scaleTriageNormalize(t *testing.T, value any, started time.Time) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	// Exactly scaleTriageStamp then scaleTriageClock (see
	// TestScaleNormalizeScanMatchesRegexp), without regexp's cost.
	return scaleNormalizeStampsAndClocks(string(raw), started)
}

func (f *scaleTriageWriterFixture) differential(t *testing.T, name string, call func(*server) *httptest.ResponseRecorder) []scaleTriageOutcome {
	t.Helper()
	warm, warmAt := f.run(t, "warm", call)
	reloaded, reopenedAt := f.run(t, "reloaded", call)
	left, right := scaleTriageNormalize(t, warm, warmAt), scaleTriageNormalize(t, reloaded, reopenedAt)
	if left != right {
		t.Fatalf("%s: reloaded outcome changed: %s", name, policyFirstDifference(left, right))
	}
	return []scaleTriageOutcome{warm, reloaded}
}

func (f *scaleTriageWriterFixture) storedSuggestions(t *testing.T) []domain.IssueSuggestion {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	rows := f.rows(t, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='issueSuggestions' ORDER BY collection_order,record_key`, workspace)
	if len(rows) == 0 {
		// Duplicate IDs in the fixture keep the collection in its historical root.
		roots := f.rows(t, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace)
		var root struct{ IssueSuggestions []domain.IssueSuggestion }
		if len(roots) != 1 {
			t.Fatalf("workspace root count = %d", len(roots))
		}
		if err := json.Unmarshal([]byte(roots[0][0].(string)), &root); err != nil {
			t.Fatal(err)
		}
		return root.IssueSuggestions
	}
	items := make([]domain.IssueSuggestion, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal([]byte(row[0].(string)), &items[i]); err != nil {
			t.Fatal(err)
		}
	}
	return items
}

type triageSuggestionOutcome struct {
	issue, kind, state, target string
}

func (f *scaleTriageWriterFixture) checkRegeneratedRows(t *testing.T, before []domain.IssueSuggestion, started time.Time, issues []string, want []triageSuggestionOutcome) []domain.IssueSuggestion {
	t.Helper()
	var retained []domain.IssueSuggestion
	for _, item := range before {
		if !slices.Contains(issues, item.IssueID) {
			retained = append(retained, item)
		}
	}
	for _, id := range issues {
		for _, item := range before {
			if item.IssueID == id && item.State == "dismissed" && !item.IsSelfTarget() {
				retained = append(retained, item)
			}
		}
	}
	var old, generated []domain.IssueSuggestion
	var got []triageSuggestionOutcome
	for _, item := range f.storedSuggestions(t) {
		if item.CreatedAt.Before(started) {
			old = append(old, item)
			continue
		}
		if !strings.HasPrefix(item.ID, "issue_suggestion_") {
			t.Fatalf("unexpected generated suggestion id %q", item.ID)
		}
		generated = append(generated, item)
		got = append(got, triageSuggestionOutcome{item.IssueID, item.Type, item.State, triageSuggestionTarget(&item)})
	}
	if !slices.Equal(got, want) || !reflect.DeepEqual(old, retained) {
		t.Fatalf("generated rows %+v, want %+v (retained rows match: %t)", got, want, reflect.DeepEqual(old, retained))
	}
	return generated
}

func (f *scaleTriageWriterFixture) checkTriagePreimage(t *testing.T, service *server, id string, want bool) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	issue, err := service.store.IssueRecord(t.Context(), workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, closeOutput := beginIndependentMetadataOutputReads(t.Context())
	defer closeOutput()
	read, found, err := service.store.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		t.Fatalf("installed triage settings found=%t, err=%v", found, err)
	}
	defer read.Close()
	settings, err := read.Select(ctx, store.MetadataRecordScope{
		Fields: []string{"workspaceSettings"}, Read: []store.RecordKey{{Kind: "teamSettings", ID: issue.Team.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer settings.Close()
	if !triageIntelligenceEnabled(settings.Data.WorkspaceSettings) || isTriageIssue(&settings.Data, &issue) != want {
		t.Fatalf("issue %s triage eligibility: feature=%t, team=%s enabled=%t, state=%s, triaged=%t, want %t", id,
			triageIntelligenceEnabled(settings.Data.WorkspaceSettings), issue.Team.ID, teamSettings(&settings.Data, issue.Team.ID).TriageEnabled,
			issue.State.Type, issue.TriagedAt != nil, want)
	}
}

func (f *scaleTriageWriterFixture) seedPublicTeamSettings(t *testing.T, update func(*domain.TeamSettings)) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.triage_team_settings", f.public, nil, func(data *domain.Bootstrap) error {
		settings := data.TeamSettings[f.public]
		settings.TeamID = f.public
		update(&settings)
		data.TeamSettings[f.public] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *scaleTriageWriterFixture) checkPublication(t *testing.T, head int64, got scaleTriageOutcome, kinds ...string) {
	t.Helper()
	changes, err := f.repository.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 100)
	if err != nil || changes.HasMore || changes.ResyncRequired || len(changes.Records) != len(kinds) ||
		len(got.State.Events) != len(kinds) || len(got.Webhooks) != len(kinds) || len(got.Realtime) != len(kinds) {
		t.Fatalf("SQL events=%d webhooks=%d realtime=%d replay=%d, want %v, error=%v", len(got.State.Events), len(got.Webhooks), len(got.Realtime), len(changes.Records), kinds, err)
	}
	for i, kind := range kinds {
		row, record := got.State.Events[i], changes.Records[i]
		if row[0] != kind || record.Seq != head+int64(i)+1 || record.Event.Type != kind || row[1] != record.Event.AggregateID {
			t.Fatalf("publication %d: SQL and journal differ from expected %s event", i, kind)
		}
		for _, raw := range []json.RawMessage{got.Webhooks[i], got.Realtime[i]} {
			var event domain.RealtimeEvent
			if err := json.Unmarshal(raw, &event); err != nil || event.Type != kind || event.AggregateID != record.Event.AggregateID {
				t.Fatalf("published event %d differs from the journal: %s (%v)", i, raw, err)
			}
		}
	}
}

func (f *scaleTriageWriterFixture) stateRequest(service *server, user domain.User, key *domain.APIKey, issueID, suggestionID string, accept, cancelled bool) *httptest.ResponseRecorder {
	r := f.literalRequest(user, key, nil)
	r.SetPathValue("id", issueID)
	r.SetPathValue("suggestionId", suggestionID)
	if cancelled {
		ctx, cancel := context.WithCancel(r.Context())
		cancel()
		r = r.WithContext(ctx)
	}
	w := httptest.NewRecorder()
	r, closeOutput := beginRequestResourceReads(r)
	defer closeOutput()
	service.updateIssueSuggestionState(w, r, accept)
	return w
}

func TestTriageProjectAcceptanceRenameRetry(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	t.Run("before-stamp", func(t *testing.T) { f.projectRenameRetry(t, false) })
	if f.reader.config.Driver != "sqlite" {
		t.Run("after-stamp", func(t *testing.T) { f.projectRenameRetry(t, true) })
	}
}

func (f *scaleTriageWriterFixture) projectRenameRetry(t *testing.T, afterStamp bool) {
	service := f.reset(t, "reopened")
	original := f.data.Workspace
	moved := original
	moved.URLKey += "-moved"
	rejected, renamed, probed, stamped := false, false, false, false
	service.store.SetWriteCommitForTesting(t, true, func() error {
		if !rejected {
			rejected = true
			return store.ErrConcurrentWrite
		}
		return nil
	}, nil, false)
	r := f.literalRequest(f.data.Viewer, nil, nil)
	r.SetPathValue("id", f.triage.ID)
	r.SetPathValue("suggestionId", "triage-s-project-triage-p-public")
	ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
		if rejected && !renamed {
			// Move the key on either side of the retry's workspace lookup.
			if afterStamp && !stamped {
				stamped = strings.Contains(q, "FROM workspace_cache_revisions") && strings.Contains(q, "FROM workspace_states")
				return
			}
			if _, err := f.repository.UpdateWorkspace(workspaceFixtureContext(t.Context()), original.URLKey, moved); err != nil {
				t.Fatal(err)
			}
			renamed = true
			t.Cleanup(func() {
				if _, err := f.repository.UpdateWorkspace(workspaceFixtureContext(context.Background()), moved.URLKey, original); err != nil {
					t.Error(err)
				}
			})
		}
		if !probed && strings.Contains(q, "FROM issue_records") && strings.Contains(q, "FOR UPDATE") {
			probed = true
			query := "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key='triage-p-public' FOR UPDATE NOWAIT"
			if f.reader.config.Driver != "mysql" {
				query = strings.Replace(query, "?", "$1", 1)
			}
			peer, err := f.reader.sqlDB(t).BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Rollback()
			var id string
			err = peer.QueryRowContext(t.Context(), query, original.URLKey).Scan(&id)
			if code := store.DatabaseErrorCode(err); code != "mysql_3572" && code != "postgres_55P03" {
				t.Errorf("project not locked before issue: %v", err)
			}
		}
	})
	r, closeOutput := beginRequestResourceReads(r.WithContext(ctx))
	defer closeOutput()
	w := httptest.NewRecorder()
	service.updateIssueSuggestionState(w, r, true)
	if !renamed || (!probed && f.reader.config.Driver != "sqlite") || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("renamed=%t probed=%t status=%d %s", renamed, probed, w.Code, w.Body)
	}
}

func TestScaleTriageSuggestionStateWriterOutcomes(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	owner, member := f.data.Viewer, f.principals[2].user
	selected := &domain.APIKey{ID: "m2-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}
	cases := []struct {
		name         string
		user         domain.User
		key          *domain.APIKey
		issue, id    string
		accept, stop bool
		code         int
	}{
		{"dismiss-project", owner, nil, f.triage.ID, "triage-s-project-triage-p-public", false, false, http.StatusOK},
		{"dismiss-unscoped-project-selected-key", owner, selected, f.triage.ID, "triage-s-project-triage-p-unscoped", false, false, http.StatusForbidden},
		{"accept-project", owner, nil, f.triage.ID, "triage-s-project-triage-p-public", true, false, http.StatusOK},
		{"accept-archived-project", owner, nil, f.triage.ID, "triage-s-project-triage-p-archived", true, false, http.StatusOK},
		{"accept-private-project-outsider", member, nil, f.triage.ID, "triage-s-project-triage-p-private", true, false, http.StatusForbidden},
		{"accept-assignee", owner, nil, f.triage.ID, "triage-s-assignee", true, false, http.StatusOK},
		{"accept-label", member, nil, f.triage.ID, "triage-s-label-real", true, false, http.StatusOK},
		{"accept-private-label-outsider", member, nil, f.triage.ID, "triage-s-label-private", true, false, http.StatusForbidden},
		{"accept-missing-label", owner, nil, f.triage.ID, "triage-s-label", true, false, http.StatusForbidden},
		{"accept-duplicate-relation", owner, nil, f.triage.ID, "triage-s-similar-" + f.visible.ID, true, false, http.StatusOK},
		{"accept-related-relation", member, nil, f.triage.ID, "triage-s-related-active", true, false, http.StatusOK},
		{"accept-missing-issue-target", owner, nil, f.triage.ID, "triage-s-similar-" + f.gone.ID, true, false, http.StatusForbidden},
		{"accept-self-relation", owner, nil, f.triage.ID, "triage-s-similar-" + f.triage.ID, true, false, http.StatusNotFound},
		{"dismiss-team", owner, nil, f.triage.ID, "triage-s-team-" + f.public, false, false, http.StatusOK},
		{"accept-same-team", owner, nil, f.triage.ID, "triage-s-team-" + f.public, true, false, http.StatusOK},
		{"accept-private-team-outsider", owner, nil, f.triage.ID, "triage-s-team-" + f.private, true, false, http.StatusForbidden},
		{"accept-team-guest", f.principals[3].user, nil, f.triage.ID, "triage-s-team-" + f.public, true, false, http.StatusForbidden},
		{"dismiss-accepted", owner, nil, f.triage.ID, "triage-s-related-" + f.visible.ID, false, false, http.StatusNotFound},
		{"dismiss-other-issue-row", owner, nil, f.triage.ID, "triage-s-other", false, false, http.StatusNotFound},
		{"dismiss-missing", owner, nil, f.triage.ID, "triage-s-missing", false, false, http.StatusNotFound},
		{"dismiss-cancelled", owner, nil, f.triage.ID, "triage-s-project-triage-p-public", false, true, http.StatusInternalServerError},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			for _, source := range []string{"warm", "reopened"} {
				t.Run(source, func(t *testing.T) {
					var head int64
					var before []domain.IssueSuggestion
					got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						head = issueGoldenHead(t, service.store, f.data.Workspace.URLKey)
						before = f.storedSuggestions(t)
						preimage := f.state(t)
						w := f.stateRequest(service, test.user, test.key, test.issue, test.id, test.accept, test.stop)
						if w.Code != http.StatusOK && !reflect.DeepEqual(preimage, f.state(t)) {
							t.Fatal("refused triage write changed SQL rows")
						}
						return w
					})
					if got.Code != test.code {
						t.Fatalf("status %d, want %d: %s", got.Code, test.code, got.Body)
					}
					if test.stop && !strings.Contains(string(got.Body), context.Canceled.Error()) {
						t.Fatalf("canceled triage response: %s", got.Body)
					}
					var kinds []string
					if test.code == http.StatusOK {
						state := "dismissed"
						if test.accept {
							state = "accepted"
						}
						var response domain.IssueSuggestion
						if err := json.Unmarshal(store.StripJSONNUL(got.Body), &response); err != nil || response.ID != test.id || response.State != state || response.IssueID != test.issue {
							t.Fatalf("suggestion result: %s (%v)", got.Body, err)
						}
						index := slices.IndexFunc(before, func(item domain.IssueSuggestion) bool { return item.ID == test.id && item.IssueID == test.issue })
						if index < 0 {
							t.Fatal("target suggestion missing from seed")
						}
						before[index] = response
						if test.accept {
							for i := range before {
								item := &before[i]
								if item.ID != test.id && item.IssueID == test.issue && item.Type == response.Type && item.State == "active" && !item.IsSelfTarget() {
									item.State, item.StateChangedAt, item.UpdatedAt = "dismissed", response.StateChangedAt, response.UpdatedAt
								}
							}
						}
						kinds = []string{"issue.suggestion_" + state}
					}
					if persisted := f.storedSuggestions(t); !reflect.DeepEqual(persisted, before) {
						t.Fatalf("persisted suggestion order or values changed: %s", policyFirstDifference(scaleTriageNormalize(t, before, time.Time{}), scaleTriageNormalize(t, persisted, time.Time{})))
					}
					f.checkPublication(t, head, got, kinds...)
				})
			}
		})
	}
	// Team acceptances that move the issue are covered by
	// TestScaleTeamMoveAcceptDifferential.
}

func TestTriageProjectRestoredDuringPrune(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	const project = "triage-p-archived"
	job := store.PostCommitJob{Workspace: f.data.Workspace.URLKey, Subject: "project", IDs: []string{project}}
	for _, size := range []int{1, 501} {
		t.Run(fmt.Sprintf("issues=%d", size), func(t *testing.T) {
			f.editBaseline = func(data *domain.Bootstrap) {
				data.IssueSuggestions = nil
				for i := range size {
					issue := f.visible
					issue.ID, issue.Number = fmt.Sprintf("prune-%03d", i), 5000+i
					issue.Identifier = fmt.Sprintf("%s-%d", issue.Team.Key, issue.Number)
					issue.SuggestedProjectIDs = []string{project}
					data.Issues = append(data.Issues, issue)
					data.IssueSuggestions = append(data.IssueSuggestions, domain.IssueSuggestion{
						ID: "suggestion-" + issue.ID, IssueID: issue.ID, Type: "project", SuggestedProjectID: project, State: "active", CreatedAt: issue.CreatedAt,
					})
				}
			}
			// The cleanup replica receives no peer events from the restoring server.
			service := f.reset(t, "reopened")
			restored := false
			restore := func() {
				t.Helper()
				if err := f.repository.ReloadWorkspace(t.Context(), job.Workspace); err != nil {
					t.Fatal(err)
				}
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), job.Workspace, "test.restore", project, nil, func(data *domain.Bootstrap) error {
					p, err := fullProjectByID(data, project)
					if err != nil {
						return err
					}
					p.ArchivedAt = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				restored = true
			}
			prunes := 0
			service.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				if event.Type == "issue.suggestions_pruned" {
					prunes++
					if size > 500 && prunes == 1 {
						restore()
					}
				}
			})
			stale := postCommitStaleSuggestion(job)
			attempts := store.IssueSuggestionWriteAttemptsForTesting()
			err := service.pruneIssueSuggestionTargets(t.Context(), job, func(item domain.IssueSuggestion) bool {
				if size == 1 && !restored && stale(item) {
					restore()
				}
				return stale(item)
			})
			attempts = store.IssueSuggestionWriteAttemptsForTesting() - attempts
			if err != nil || !restored || prunes != size/500 || attempts < int64(prunes+2) {
				t.Fatalf("restore=%t committed batches=%d attempts=%d err=%v", restored, prunes, attempts, err)
			}
			last := fmt.Sprintf("prune-%03d", size-1)
			if rows := f.storedSuggestions(t); len(rows) != 1 || rows[0].IssueID != last || rows[0].SuggestedProjectID != project {
				t.Fatalf("expected only the restored suggestion for %s, got %d rows", last, len(rows))
			}
			if issue, err := f.repository.IssueRecord(t.Context(), job.Workspace, last); err != nil || !slices.Equal(issue.SuggestedProjectIDs, []string{project}) {
				t.Fatalf("remaining project targets=%v err=%v", issue.SuggestedProjectIDs, err)
			}
		})
	}
}

func TestScaleTriagePruneWriterOutcomes(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	check := func(t *testing.T, job store.PostCommitJob, remove func(domain.IssueSuggestion) bool) {
		t.Helper()
		stale := remove
		if job.Subject != "" {
			stale = postCommitStaleSuggestion(job)
		}
		for _, source := range []string{"warm", "reopened"} {
			t.Run(source, func(t *testing.T) {
				var head int64
				var before []domain.IssueSuggestion
				got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
					head = issueGoldenHead(t, service.store, f.data.Workspace.URLKey)
					before = f.storedSuggestions(t)
					if err := service.pruneIssueSuggestionTargets(t.Context(), job, stale); err != nil {
						t.Fatal(err)
					}
					return nil
				})
				want := before
				if job.Workspace == f.data.Workspace.URLKey {
					want = slices.DeleteFunc(slices.Clone(before), remove)
				}
				if job.Subject != "" && (len(want) == len(before) || !slices.ContainsFunc(want, stale)) {
					t.Fatal("expected both a removed and a retained cleanup candidate")
				}
				if persisted := f.storedSuggestions(t); !reflect.DeepEqual(want, persisted) {
					t.Fatalf("pruned suggestions differ in content or order: %s", policyFirstDifference(scaleTriageNormalize(t, want, time.Time{}), scaleTriageNormalize(t, persisted, time.Time{})))
				}
				if len(want) == len(before) {
					f.checkPublication(t, head, got)
				} else {
					f.checkPublication(t, head, got, "issue.suggestions_pruned")
				}
			})
		}
	}
	workspace := f.data.Workspace.URLKey
	t.Run("project-across-issues", func(t *testing.T) {
		// The job also names a project that is active again at cleanup.
		job := store.PostCommitJob{Workspace: workspace, Subject: "project", IDs: []string{"triage-p-public", "triage-p-mixed", "triage-p-private"}}
		f.editBaseline = func(data *domain.Bootstrap) {
			archived := time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC)
			for i := range data.Projects {
				switch data.Projects[i].ID {
				case "triage-p-public", "triage-p-mixed":
					data.Projects[i].ArchivedAt = &archived
				}
			}
		}
		defer func() { f.editBaseline = nil }()
		check(t, job, func(item domain.IssueSuggestion) bool {
			return item.Type == "project" && (item.SuggestedProjectID == "triage-p-public" || item.SuggestedProjectID == "triage-p-mixed")
		})
	})
	t.Run("issue-targets", func(t *testing.T) {
		job := store.PostCommitJob{Workspace: workspace, Subject: "issue", IDs: []string{f.visible.ID, f.hidden.ID, f.gone.ID}}
		check(t, job, func(item domain.IssueSuggestion) bool {
			return (item.Type == "similarIssue" || item.Type == "relatedIssue") && item.SuggestedIssueID == f.gone.ID
		})
	})
	for _, test := range []struct {
		name  string
		stale func(domain.IssueSuggestion) bool
	}{
		{"assignee", func(item domain.IssueSuggestion) bool { return item.Type == "assignee" }},
		{"label-and-team", func(item domain.IssueSuggestion) bool {
			return item.Type == "label" || item.Type == "team" && item.SuggestedTeamID == f.private
		}},
		{"dismissed-only", func(item domain.IssueSuggestion) bool { return item.State == "dismissed" }},
		{"nothing", func(domain.IssueSuggestion) bool { return false }},
	} {
		t.Run(test.name, func(t *testing.T) {
			check(t, store.PostCommitJob{Workspace: workspace}, test.stale)
		})
	}
	t.Run("missing-workspace", func(t *testing.T) {
		check(t, store.PostCommitJob{Workspace: "triage-missing-workspace"}, func(domain.IssueSuggestion) bool { return true })
	})
}

// Concurrent writers on one issue must match one of the two commit orders.
func TestScaleTriageWriterConcurrentSameIssue(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	owner := f.data.Viewer
	first := func(service *server) *httptest.ResponseRecorder {
		return f.stateRequest(service, owner, nil, f.triage.ID, "triage-s-assignee", true, false)
	}
	second := func(service *server) *httptest.ResponseRecorder {
		return f.stateRequest(service, owner, nil, f.triage.ID, "triage-s-project-triage-p-public", false, false)
	}
	expected := map[string]bool{}
	for _, order := range [][2]func(*server) *httptest.ResponseRecorder{{first, second}, {second, first}} {
		got, started := f.run(t, "warm", func(service *server) *httptest.ResponseRecorder {
			for _, call := range order {
				if w := call(service); w.Code != http.StatusOK {
					t.Fatalf("sequential write: %d %s", w.Code, w.Body)
				}
			}
			return nil
		})
		expected[scaleTriageNormalize(t, got.State, started)] = true
	}
	for _, source := range []string{"warm", "reloaded"} {
		for attempt := range 3 {
			got, started := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
				var wait sync.WaitGroup
				codes := make([]int, 2)
				for index, call := range []func(*server) *httptest.ResponseRecorder{first, second} {
					wait.Add(1)
					go func() {
						defer wait.Done()
						codes[index] = call(service).Code
					}()
				}
				wait.Wait()
				if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
					t.Errorf("concurrent writers failed: %v", codes)
				}
				return nil
			})
			if state := scaleTriageNormalize(t, got.State, started); !expected[state] {
				t.Fatalf("%s attempt %d: concurrent state matches neither sequential order", source, attempt)
			}
		}
	}
}

// The regeneration shape (runTriageIntelligence / generate): the literal
// storeTriageSuggestions callback removes an issue's rows and re-appends its
// dismissed rows and new suggestions, while other scoped issues' rows keep
// their positions. Generated IDs are fixed so stored rows compare exactly.
func TestScaleTriageRegenerationWriterOutcomes(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	at := time.Date(2026, 4, 5, 6, 7, 8, 9, time.UTC)
	generated := func(issueID, prefix string) []domain.IssueSuggestion {
		var items []domain.IssueSuggestion
		for index, target := range []struct{ kind, id string }{
			{"project", "triage-p-public"}, {"project", "triage-p-unscoped"}, {"label", "triage-l-public"},
			{"relatedIssue", f.visible.ID}, {"assignee", f.data.Viewer.ID},
		} {
			item := domain.IssueSuggestion{ID: prefix + target.id, IssueID: issueID, Type: target.kind, State: "active",
				StateChangedAt: at, CreatedAt: at, UpdatedAt: at, Metadata: map[string]any{"rank": index + 1, "source": triageSourceHeuristic}}
			switch target.kind {
			case "project":
				item.SuggestedProjectID = target.id
			case "label":
				item.SuggestedLabelID = target.id
			case "assignee":
				item.SuggestedUserID = target.id
			default:
				item.SuggestedIssueID = target.id
			}
			items = append(items, item)
		}
		return items
	}
	for _, test := range []struct {
		name        string
		scope       []string
		regenerated []string
		auto        bool
	}{
		{"single-issue", []string{f.triage.ID}, []string{f.triage.ID}, false},
		{"single-issue-auto-actions", []string{f.triage.ID, f.visible.ID}, []string{f.triage.ID}, true},
		{"other-scoped-issue-keeps-position", []string{f.visible.ID, f.triage.ID}, []string{f.triage.ID}, false},
		{"two-issues", []string{f.triage.ID, f.visible.ID}, []string{f.visible.ID, f.triage.ID}, false},
		{"no-rows-issue", []string{f.hidden.ID}, []string{f.hidden.ID}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.prepare = nil
			if test.auto {
				f.prepare = func(t *testing.T) {
					if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.triage_writer_auto", "", nil, func(data *domain.Bootstrap) error {
						settings := &data.WorkspaceSettings.FeatureSettings.TriageIntelligence
						settings.LabelAction, settings.RelatedAction, settings.AssigneeAction, settings.ProjectAction = "auto", "auto", "auto", "auto"
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			defer func() { f.prepare = nil }()
			for _, source := range []string{"warm", "reopened"} {
				t.Run(source, func(t *testing.T) {
					workspace := f.data.Workspace.URLKey
					var head int64
					var want []domain.IssueSuggestion
					versions := map[string]int64{}
					got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						head = issueGoldenHead(t, service.store, workspace)
						before := f.storedSuggestions(t)
						for _, item := range before {
							if !slices.Contains(test.regenerated, item.IssueID) {
								want = append(want, item)
							}
						}
						var input store.IssueSuggestionWrite
						for _, id := range test.regenerated {
							issue, err := service.store.IssueRecord(t.Context(), workspace, id)
							if err != nil {
								t.Fatal(err)
							}
							versions[id] = issue.Version
							for _, item := range before {
								if item.IssueID == id && item.State == "dismissed" {
									want = append(want, item)
								}
							}
							for _, item := range generated(id, "regen-"+id+"-") {
								input.Users = append(input.Users, item.SuggestedUserID)
								input.Projects = append(input.Projects, item.SuggestedProjectID)
								input.Labels = append(input.Labels, item.SuggestedLabelID)
								if (id == f.triage.ID && item.SuggestedProjectID == "triage-p-public") || (id == f.visible.ID && item.Type == "relatedIssue") {
									continue
								}
								if test.auto {
									item.State = "accepted"
								}
								want = append(want, item)
							}
						}
						ctx, closeOwned := beginIndependentMetadataOutputReads(t.Context())
						defer closeOwned()
						ctx = store.ContextWithActor(ctx, f.data.Viewer)
						ctx = store.ContextWithIssueSuggestionWrite(store.WithIssueRecordMutations(ctx, test.scope...), input)
						err := service.store.MutateWorkspace(ctx, workspace, "issue.suggestions_refreshed", test.regenerated[0], nil, func(data *domain.Bootstrap) error {
							for _, id := range test.regenerated {
								issue, err := issueByID(data, id)
								if err != nil {
									return err
								}
								storeTriageSuggestions(data, issue, generated(id, "regen-"+id+"-"), at, triageSourceHeuristic, "thinking")
								issue.Version++
							}
							return nil
						})
						if err != nil {
							t.Fatal(err)
						}
						return nil
					})
					f.checkPublication(t, head, got, "issue.suggestions_refreshed")
					actual, _ := json.Marshal(f.storedSuggestions(t))
					expected, _ := json.Marshal(want)
					if string(actual) != string(expected) {
						t.Fatalf("persisted suggestion order or state changed: %s", policyFirstDifference(string(expected), string(actual)))
					}
					for _, id := range test.regenerated {
						issue, err := f.repository.IssueRecord(t.Context(), workspace, id)
						if err != nil || issue.Version != versions[id]+1 || issue.SuggestionsSource != triageSourceHeuristic || issue.SuggestionsGeneratedAt == nil || !issue.SuggestionsGeneratedAt.Equal(at) {
							t.Fatalf("regenerated issue %s version=%d, source=%s, generated=%v, err=%v", id, issue.Version, issue.SuggestionsSource, issue.SuggestionsGeneratedAt, err)
						}
						if test.auto && (issue.Project == nil || issue.Project.ID != "triage-p-unscoped" || issue.Assignee == nil || issue.Assignee.ID != f.data.Viewer.ID ||
							!slicesContainsIssueLabel(issue.Labels, "triage-l-public") || !hasIssueRelation(&issue, f.visible.ID, "related")) {
							t.Fatal("regeneration auto actions were not persisted")
						}
					}
				})
			}
		})
	}
}

// generateTriageIntelligenceForIssues: the heuristic callback scores complete
// projects, labels and users inside the bounded write. Titles share words so
// candidate search finds the related issue.
func TestScaleTriageGenerateWriterOutcomes(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	workspace := f.data.Workspace.URLKey
	triage := func(settings func(*domain.TriageIntelligenceSettings), triaged ...string) func(*testing.T) {
		return func(t *testing.T) {
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.triage_generate_settings", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
				settings(&data.WorkspaceSettings.FeatureSettings.TriageIntelligence)
				data.Projects = append(data.Projects, domain.Project{ID: "triage-p-vehicle", Name: "Vehicle marketplace", Summary: "Marketplace image preview work", TeamIDs: []string{f.public}})
				data.Labels = append(data.Labels, domain.IssueLabel{ID: "triage-l-preview", Name: "Image preview", Description: "Vehicle marketplace image preview"})
				for index, id := range []string{f.triage.ID, f.visible.ID} {
					issue, err := issueByID(data, id)
					if err != nil {
						return err
					}
					issue.Title = []string{"Vehicle marketplace image preview", "Vehicle marketplace image preview component"}[index]
					issue.Description = "Reusable vehicle marketplace image preview for listings."
					issue.SuggestionsGeneratedAt = nil
					issue.State = domain.WorkflowState{ID: "triage-started", Name: "Started", Type: "started", TeamID: f.public}
					if slices.Contains(triaged, id) {
						issue.State = domain.WorkflowState{ID: "triage-backlog", Name: "Triage", Type: "backlog", TeamID: f.public}
						issue.TriagedAt = nil
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.seedPublicTeamSettings(t, func(team *domain.TeamSettings) { team.TriageEnabled = true })
		}
	}
	generate := func(ids ...string) func(*server) *httptest.ResponseRecorder {
		return func(service *server) *httptest.ResponseRecorder {
			r := f.literalRequest(f.data.Viewer, nil, nil)
			r, closeOutput := beginRequestResourceReads(r)
			defer closeOutput()
			results, err := service.generateTriageIntelligenceForIssues(r.Context(), workspace, ids)
			w := httptest.NewRecorder()
			if errors.Is(err, store.ErrNoMutation) {
				w.WriteHeader(http.StatusNoContent)
				return w
			} else if err != nil {
				t.Fatal(err)
			}
			writeJSON(w, http.StatusOK, results)
			return w
		}
	}
	suggest := func(settings *domain.TriageIntelligenceSettings) {
		settings.AssigneeAction, settings.ProjectAction, settings.LabelAction = "suggest", "suggest", "suggest"
		settings.DuplicateAction, settings.RelatedAction, settings.TeamAction = "suggest", "suggest", "hide"
	}
	auto := func(settings *domain.TriageIntelligenceSettings) {
		suggest(settings)
		settings.ProjectAction, settings.LabelAction, settings.RelatedAction, settings.DuplicateAction = "auto", "auto", "auto", "auto"
	}
	for _, test := range []struct {
		name    string
		prepare func(*testing.T)
		ids     []string
		want    []string
		auto    bool
	}{
		{"single-suggest", triage(suggest, f.triage.ID), []string{f.triage.ID}, []string{f.triage.ID}, false},
		{"single-auto-apply", triage(auto, f.triage.ID), []string{f.triage.ID}, []string{f.triage.ID}, true},
		{"batch-without-candidates", triage(suggest, f.triage.ID), []string{f.hidden.ID, f.triage.ID, f.gone.ID}, []string{f.triage.ID}, false},
		{"not-triage", triage(suggest), []string{f.triage.ID}, nil, false},
		{"scoped-candidate", triage(suggest, f.triage.ID), []string{f.visible.ID, f.triage.ID}, []string{f.triage.ID}, false},
		{"mutual-candidates", triage(suggest, f.triage.ID, f.visible.ID), []string{f.triage.ID, f.visible.ID}, []string{f.triage.ID, f.visible.ID}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.prepare = test.prepare
			defer func() { f.prepare = nil }()
			for _, source := range []string{"warm", "reopened"} {
				t.Run(source, func(t *testing.T) {
					var head int64
					var before scaleTriageState
					var suggestions []domain.IssueSuggestion
					versions := map[string]int64{}
					got, started := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						f.checkTriagePreimage(t, service, f.triage.ID, len(test.want) != 0)
						head = issueGoldenHead(t, service.store, workspace)
						before, suggestions = f.state(t), f.storedSuggestions(t)
						for _, id := range test.want {
							issue, err := service.store.IssueRecord(t.Context(), workspace, id)
							if err != nil {
								t.Fatal(err)
							}
							versions[id] = issue.Version
						}
						return generate(test.ids...)(service)
					})
					if len(test.want) == 0 {
						before.Events = nil
						if got.Code != http.StatusNoContent || len(got.Body) != 0 || !reflect.DeepEqual(got.State, before) {
							t.Fatalf("non-triage issue generated changes (status %d)", got.Code)
						}
						f.checkPublication(t, head, got)
						return
					}
					var result []domain.Issue
					if err := json.Unmarshal(got.Body, &result); got.Code != http.StatusOK || err != nil || len(result) != len(test.want) {
						t.Fatalf("generation response %d: %s (%v)", got.Code, got.Body, err)
					}
					state := "active"
					if test.auto {
						state = "accepted"
					}
					var want []triageSuggestionOutcome
					for i, id := range test.want {
						target := f.visible.ID
						if id == target {
							target = f.triage.ID
						}
						want = append(want, triageSuggestionOutcome{id, "similarIssue", state, target},
							triageSuggestionOutcome{id, "project", state, "triage-p-vehicle"}, triageSuggestionOutcome{id, "label", state, "triage-l-preview"})
						issue, err := f.repository.IssueRecord(t.Context(), workspace, id)
						if err != nil || issue.Version != versions[id] || issue.SuggestionsSource != triageSourceHeuristic ||
							issue.SuggestionsGeneratedAt == nil || result[i].ID != id || result[i].SuggestionsSource != issue.SuggestionsSource || result[i].Version != issue.Version {
							t.Fatalf("generated issue %s source=%s version=%d, err=%v", id, issue.SuggestionsSource, issue.Version, err)
						}
						if test.auto {
							if issue.Project == nil || issue.Project.ID != "triage-p-vehicle" || !slices.Equal(issueLabelIDs(issue.Labels), []string{"triage-l-preview"}) ||
								!hasIssueRelation(&issue, target, "duplicate") || len(issue.SuggestedLabelIDs) != 0 || len(issue.SuggestedDuplicateIDs) != 0 {
								t.Fatal("generated auto actions or cleared active targets did not persist")
							}
						} else if issue.Project != nil || len(issue.Labels) != 0 || !slices.Equal(issue.SuggestedDuplicateIDs, []string{target}) ||
							!slices.Equal(issue.SuggestedLabelIDs, []string{"triage-l-preview"}) || !slices.Equal(issue.SuggestedProjectIDs, []string{"triage-p-vehicle"}) {
							t.Fatal("generated suggestions changed issue fields or lost active targets")
						}
					}
					f.checkRegeneratedRows(t, suggestions, started, test.want, want)
					f.checkPublication(t, head, got, "issue.suggestions_generated")
				})
			}
		})
	}
	// Auto-applied team moves are covered by
	// TestScaleTeamMoveAutoApplyDifferential.
}

// runTriageIntelligence through the "Run again" route: heuristic and
// model-backed runs (a fixed model reply over the bounded projected context)
// write ordered suggestions and one event. Reopening preserves the model prompt.
func TestScaleTriageRunWriterOutcomes(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	workspace := f.data.Workspace.URLKey
	setup := func(settings func(*domain.TriageIntelligenceSettings), triaged bool) func(*testing.T) {
		return func(t *testing.T) {
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.triage_run_settings", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
				settings(&data.WorkspaceSettings.FeatureSettings.TriageIntelligence)
				issue, err := issueByID(data, f.triage.ID)
				if err != nil {
					return err
				}
				issue.Title, issue.Description = "Public preview bug in marketplace", "The public marketplace image preview crashes."
				issue.State = domain.WorkflowState{ID: "triage-started", Name: "Started", Type: "started", TeamID: f.public}
				if triaged {
					issue.State = domain.WorkflowState{ID: "triage-backlog", Name: "Triage", Type: "backlog", TeamID: f.public}
					issue.TriagedAt = nil
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.seedPublicTeamSettings(t, func(team *domain.TeamSettings) { team.TriageEnabled = true })
		}
	}
	suggest := func(settings *domain.TriageIntelligenceSettings) {
		settings.AssigneeAction, settings.ProjectAction, settings.LabelAction = "suggest", "suggest", "suggest"
		settings.DuplicateAction, settings.RelatedAction, settings.TeamAction = "suggest", "suggest", "hide"
	}
	auto := func(settings *domain.TriageIntelligenceSettings) {
		suggest(settings)
		settings.ProjectAction, settings.LabelAction, settings.RelatedAction = "auto", "auto", "auto"
	}
	provider := &triageAIProvider{reply: func() string {
		return `{"duplicate":null,"related":[{"identifier":"` + f.visible.Identifier + `","reasons":["Same preview area"]}],"assignee":{"name":"` + f.data.Viewer.Name + `","reasons":["Leads it"]},"project":{"name":"Public","reasons":["Named"]},"labels":[{"name":"Bug","reasons":["A crash"]}],"team":null,"thinking":"Preview crash in the public project."}`
	}}
	upstream := httptest.NewServer(provider)
	t.Cleanup(upstream.Close)
	refresh := func(model bool) func(*server) *httptest.ResponseRecorder {
		return func(service *server) *httptest.ResponseRecorder {
			if model {
				service.agent = appconfig.AgentConfig{Enabled: true, BaseURL: upstream.URL, Model: "model", MaxOutputTokens: 800, Timeout: 5 * time.Second}
				service.agentClient = upstream.Client()
			}
			r := f.literalRequest(f.data.Viewer, nil, nil)
			r.SetPathValue("id", f.triage.ID)
			r, closeOutput := beginRequestResourceReads(r)
			defer closeOutput()
			w := httptest.NewRecorder()
			service.refreshIssueSuggestions(w, r)
			return w
		}
	}
	for _, test := range []struct {
		name    string
		prepare func(*testing.T)
		model   bool
		auto    bool
		code    int
	}{
		{"heuristic-suggest", setup(suggest, true), false, false, http.StatusOK},
		{"heuristic-auto", setup(auto, true), false, true, http.StatusOK},
		{"model-suggest", setup(suggest, true), true, false, http.StatusOK},
		{"model-auto", setup(auto, true), true, true, http.StatusOK},
		{"not-triage", setup(suggest, false), false, false, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.prepare = test.prepare
			defer func() { f.prepare = nil }()
			provider.mu.Lock()
			provider.prompts = nil
			provider.mu.Unlock()
			for _, source := range []string{"warm", "reopened"} {
				t.Run(source, func(t *testing.T) {
					var head, version int64
					var before scaleTriageState
					var suggestions []domain.IssueSuggestion
					got, started := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						f.checkTriagePreimage(t, service, f.triage.ID, test.code == http.StatusOK)
						head = issueGoldenHead(t, service.store, workspace)
						before, suggestions = f.state(t), f.storedSuggestions(t)
						issue, err := service.store.IssueRecord(t.Context(), workspace, f.triage.ID)
						if err != nil {
							t.Fatal(err)
						}
						version = issue.Version
						return refresh(test.model)(service)
					})
					if got.Code != test.code {
						t.Fatalf("status %d, want %d: %s", got.Code, test.code, got.Body)
					}
					if test.code != http.StatusOK {
						before.Events = nil
						if !strings.Contains(string(got.Body), "issue is not in triage") || !reflect.DeepEqual(got.State, before) {
							t.Fatalf("bad refresh changed durable rows: %s", got.Body)
						}
						f.checkPublication(t, head, got)
						return
					}
					var want []triageSuggestionOutcome
					var labels []string
					kind, thinking := triageSourceHeuristic, ""
					if test.model {
						kind, thinking = triageSourceAI, "Preview crash in the public project."
					} else {
						data, found := f.repository.WorkspaceMetadata(workspace)
						index := slices.IndexFunc(data.Labels, func(label domain.IssueLabel) bool { return label.Name == "Bug" })
						if !found || index < 0 {
							t.Fatal("seeded Bug label missing")
						}
						label, state := data.Labels[index].ID, "active"
						if test.auto {
							state, labels = "accepted", []string{label}
						}
						want = []triageSuggestionOutcome{{f.triage.ID, "label", state, label}}
					}
					persisted := f.checkRegeneratedRows(t, suggestions, started, []string{f.triage.ID}, want)
					var result []domain.IssueSuggestion
					if err := json.Unmarshal(got.Body, &result); err != nil || result == nil || !slices.EqualFunc(result, persisted, func(a, b domain.IssueSuggestion) bool {
						return reflect.DeepEqual(a, b)
					}) {
						t.Fatalf("refresh response differs from persisted generated rows: %s (%v)", got.Body, err)
					}
					issue, err := f.repository.IssueRecord(t.Context(), workspace, f.triage.ID)
					if err != nil || issue.Version != version+1 || issue.SuggestionsSource != kind || issue.SuggestionsThinking != thinking ||
						issue.SuggestionsGeneratedAt == nil || !slices.Equal(issueLabelIDs(issue.Labels), labels) {
						t.Fatalf("refreshed issue version=%d source=%s thinking=%q labels=%v, err=%v", issue.Version, issue.SuggestionsSource, issue.SuggestionsThinking, issueLabelIDs(issue.Labels), err)
					}
					f.checkPublication(t, head, got, "issue.suggestions_refreshed")
				})
			}
			if test.model {
				provider.mu.Lock()
				prompts := slices.Clone(provider.prompts)
				provider.mu.Unlock()
				if len(prompts) != 2 || prompts[1] != prompts[0] {
					t.Fatalf("model prompts differ across sources (%d calls)", len(prompts))
				}
			}
		})
	}
	// Runs whose team suggestions auto-move the issue are covered by
	// TestScaleTeamMoveAutoApplyDifferential.
}
