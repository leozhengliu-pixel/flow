package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// PATCH /api/issue-records/{id} through UpdateIssueRecord and the destination
// checks: plain edits, markdown/structured/legacy-editor
// descriptions with mentions and former-member checks against the previous
// state and queued collaboration updates, team moves (labels, states,
// documents, children, projects, numbering and notification audience),
// destination project/cycle/assignee checks, private teams, guests and
// credentials, cancellation, concurrent writers and the stale-close/archive
// automation. Field edits and team moves pin warm and SQL-reloaded outcomes.

var scaleIssueUpdateCollaboration = regexp.MustCompile(`collab_\d+_[0-9a-f]{16}`)

type scaleIssueUpdateState struct {
	scaleTeamMoveState
	Collaboration [][]any
}

type scaleIssueUpdateOutcome struct {
	Code                int
	Body                json.RawMessage
	State               scaleIssueUpdateState
	Webhooks, Realtime  []json.RawMessage
	Installed, Reloaded json.RawMessage
}

type scaleIssueUpdateFixture struct {
	scaleTeamMoveFixture
	former           domain.User
	reloadOracle     *store.SQLiteStore
	afterIssueUpdate func(string)
}

type scaleIssueUpdateCase struct {
	name string
	opts scaleTeamMoveOptions
	// edit adjusts the moved issue after the team-move seed.
	edit            func(*domain.Issue)
	setup           func(*testing.T)
	user            domain.User
	key             *domain.APIKey
	issue           string
	patchIdentifier string
	body            map[string]any
	authDisabled    bool
	stop            bool
	code            int
	cyclePromotesTo string
	labelOrder      []string
	// check inspects the verified outcome.
	check func(*testing.T, scaleIssueUpdateOutcome)
}

func scaleIssueUpdateSetup(t *testing.T) scaleIssueUpdateFixture {
	t.Helper()
	f := scaleIssueUpdateFixture{scaleTeamMoveFixture: scaleTeamMoveSetup(t)}
	repo, workspace := f.repository, f.data.Workspace.URLKey
	_, f.former = resourceAccessScaleJoin(t, f.scalePlatformFixture, "former-member", idgen.New("iu-former-")+"@example.test", "member", f.public)
	if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, f.former.ID); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.issue_update_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = append(data.Cycles,
			domain.Cycle{ID: "iu-cycle-public", TeamID: f.public, Number: 1, Name: "Public", Status: "current", StartsAt: at, EndsAt: at.AddDate(1, 0, 0), CreatedAt: at, UpdatedAt: at},
			domain.Cycle{ID: "iu-cycle-private", TeamID: f.private, Number: 1, Name: "Private", Status: "current", StartsAt: at, EndsAt: at.AddDate(1, 0, 0), CreatedAt: at, UpdatedAt: at},
			domain.Cycle{ID: "iu-cycle-parent", TeamID: "tm-parent", Number: 1, Name: "Parent", Status: "current", StartsAt: at, EndsAt: at.AddDate(1, 0, 0), CreatedAt: at, UpdatedAt: at})
		if data.CycleSettings == nil {
			data.CycleSettings = map[string]domain.CycleSettings{}
		}
		data.CycleSettings[f.public] = domain.CycleSettings{Enabled: true}
		data.CycleSettings["tm-parent"] = domain.CycleSettings{Enabled: true, AutoAddStarted: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	full, ok := repo.BootstrapFor(workspace)
	if !ok {
		t.Fatal("issue update fixture workspace missing")
	}
	var err error
	if f.baseline, err = json.Marshal(full); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f scaleIssueUpdateFixture) state(t *testing.T) scaleIssueUpdateState {
	t.Helper()
	return scaleIssueUpdateState{
		scaleTeamMoveState: f.scaleTeamMoveFixture.state(t),
		Collaboration:      f.rows(t, `SELECT document_id,update_id,client_id,update_data FROM document_collaboration_updates WHERE workspace_key=? ORDER BY document_id,update_id`, f.data.Workspace.URLKey),
	}
}

// prepare seeds the team-move fixture, then the case's issue edit and setup.
func (f scaleIssueUpdateFixture) prepare(test scaleIssueUpdateCase) func(*testing.T) {
	seed := f.scaleTeamMoveFixture.prepare(test.opts)
	return func(t *testing.T) {
		seed(t)
		repo, workspace := f.repository, f.data.Workspace.URLKey
		f.exec(t, `DELETE FROM document_collaboration_updates WHERE workspace_key=?`, workspace)
		if test.edit != nil {
			id := test.issue
			if err := repo.MutateWorkspace(store.WithIssueRecordMutations(workspaceFixtureContext(t.Context()), id), workspace, "scale_p21.issue_update_issue", id, nil, func(data *domain.Bootstrap) error {
				issue, err := issueByID(data, id)
				if err != nil {
					return err
				}
				test.edit(issue)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if test.setup != nil {
			test.setup(t)
		}
	}
}

// prepareTriageReset saves a complete case preimage so each source can restore
// it without repeating the team, issue and action settings writes.
func (f *scaleIssueUpdateFixture) prepareTriageReset(t *testing.T, prepare func(*testing.T)) {
	t.Helper()
	oracle, err := store.OpenDatabase(f.reader.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oracle.Close() })
	f.reloadOracle = oracle

	prepare(t)
	f.sequence = f.currentSequence(t)
	workspace := f.data.Workspace.URLKey
	full, ok := f.repository.BootstrapFor(workspace)
	if !ok {
		t.Fatal("workspace missing")
	}
	if f.baseline, err = json.Marshal(full); err != nil {
		t.Fatal(err)
	}
	f.scaleTriageWriterFixture.prepare = f.resetTriageSideTables
}

func (f scaleIssueUpdateFixture) resetTriageSideTables(t *testing.T) {
	t.Helper()
	f.resetSequenceAndAliases(t)
	f.exec(t, `DELETE FROM document_collaboration_updates WHERE workspace_key=?`, f.data.Workspace.URLKey)
}

func (f scaleIssueUpdateFixture) patch(service *server, user domain.User, key *domain.APIKey, id string, body any, cancelled bool) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPatch, "/api/issue-records/"+id, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	r.SetPathValue("workspaceKey", f.data.Workspace.URLKey)
	r.SetPathValue("workspace", f.data.Workspace.URLKey)
	r.SetPathValue("id", id)
	ctx := context.WithValue(r.Context(), authUserContextKey{}, user)
	ctx = store.ContextWithActor(ctx, user)
	if key != nil {
		ctx = context.WithValue(ctx, apiKeyContextKey{}, *key)
	}
	if cancelled {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		cancel()
	}
	r = r.WithContext(ctx)
	r, closeOutput := beginRequestResourceReads(r)
	defer closeOutput()
	w := httptest.NewRecorder()
	service.updateIssueRecord(w, r)
	return w
}

func (f scaleIssueUpdateFixture) run(t *testing.T, source string, call func(*server) *httptest.ResponseRecorder) (scaleIssueUpdateOutcome, time.Time) {
	t.Helper()
	started := time.Now().UTC()
	service := f.reset(t, source)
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
	service.store.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		realtime(workspace, event)
		if event.Type == "issue.updated" && f.afterIssueUpdate != nil {
			f.afterIssueUpdate(event.AggregateID)
		}
	})
	// A test view shares the database of the store that opened it, whose
	// commit hook publishes notification.created through its own sink.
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
		t.Fatalf("%s: bounded issue update decoded full metadata (%d) or retained work (%d)", source,
			service.store.WorkspaceMetadataDecodes(), service.store.MetadataWorkUsedForTesting())
	}
	got.Installed = f.installed(t, service.store)
	got.Reloaded = f.reloaded(t)
	nul := strings.NewReplacer(`\u0000`, "")
	if installed, reloaded := nul.Replace(string(got.Installed)), nul.Replace(string(got.Reloaded)); installed != reloaded {
		t.Fatalf("%s: installed image differs from the SQL reload: %s", source, policyFirstDifference(installed, reloaded))
	}
	return got, started
}

func issueGoldenHead(t *testing.T, repo *store.SQLiteStore, workspace string) int64 {
	t.Helper()
	head, err := repo.WorkspaceChangeHead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func (f scaleIssueUpdateFixture) checkIssueGoldenEvents(t *testing.T, head int64, got scaleIssueUpdateOutcome, want ...string) []store.ChangeRecord {
	t.Helper()
	changes, err := f.repository.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 100)
	if err != nil || changes.HasMore || changes.ResyncRequired || len(changes.Records) != len(want) ||
		len(got.State.Events) != len(want) || len(got.Webhooks) != len(want) {
		t.Fatalf("SQL events=%d webhooks=%d replay=%d, want %v, replay error=%v", len(got.State.Events), len(got.Webhooks), len(changes.Records), want, err)
	}
	primary := 0
	for _, raw := range got.Realtime {
		var event domain.RealtimeEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		if event.Type == "notification.created" && len(want) != 0 {
			continue
		}
		if primary >= len(want) || event.Type != want[primary] || event.AggregateID != changes.Records[primary].Event.AggregateID {
			t.Fatalf("realtime event %d = %s on %s, want sequence %v", primary, event.Type, event.AggregateID, want)
		}
		primary++
	}
	if primary != len(want) {
		t.Fatalf("realtime published %d primary events, want %v", primary, want)
	}
	for i, kind := range want {
		durable, sql := changes.Records[i], got.State.Events[i]
		var sqlPayload, sqlPrevious json.RawMessage
		if raw, _ := sql[2].(string); raw != "" {
			sqlPayload = json.RawMessage(raw)
		}
		if raw, _ := sql[3].(string); raw != "" {
			sqlPrevious = json.RawMessage(raw)
		}
		var hook domain.DomainEvent
		if err := json.Unmarshal(got.Webhooks[i], &hook); err != nil || durable.Event.Type != kind || sql[0] != kind || hook.Type != kind ||
			durable.Seq != head+int64(i)+1 || hook.AggregateID != durable.Event.AggregateID || sql[1] != hook.AggregateID ||
			!reflect.DeepEqual(notificationsJSON(t, hook.Payload), notificationsJSON(t, durable.Event.Payload)) ||
			!reflect.DeepEqual(notificationsJSON(t, hook.Payload), notificationsJSON(t, sqlPayload)) ||
			!reflect.DeepEqual(notificationsJSON(t, hook.PreviousValues), notificationsJSON(t, sqlPrevious)) {
			t.Fatalf("event %d (%s) differs across SQL, replay and webhook, error=%v", i, kind, err)
		}
	}
	return changes.Records
}

func (f scaleIssueUpdateFixture) reloaded(t *testing.T) json.RawMessage {
	t.Helper()
	if oracle := f.reloadOracle; oracle != nil {
		// Reuse the connection and recover the generation from SQL for every
		// comparison, including when the last request made no changes.
		workspace := f.data.Workspace.URLKey
		decodes := oracle.WorkspaceMetadataDecodes()
		if err := oracle.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
		var readRoot bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "FROM workspace_states") {
				readRoot = true
			}
		})
		if err := oracle.ReloadWorkspace(ctx, workspace); err != nil {
			t.Fatal(err)
		}
		if !readRoot || oracle.WorkspaceMetadataDecodes() != decodes {
			t.Fatal("issue update oracle did not reload its bounded source from SQL")
		}
		return f.installed(t, oracle)
	}
	return f.installed(t, f.comparisonStore(t))
}

func TestScaleIssueUpdateComparisonReload(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	logs := captureHealthLog(t)
	before := f.reloaded(t)
	f.prepare(scaleIssueUpdateCase{})(t)
	after := f.reloaded(t)
	if bytes.Equal(before, after) || !bytes.Contains(after, []byte("tm-doc-a")) {
		t.Fatal("comparison missed the new documents")
	}
	if !bytes.Equal(after, f.reloaded(t)) {
		t.Fatal("unchanged SQL rows produced a different comparison")
	}
	if opens := strings.Count(logs.String(), "startup metadata preparation"); opens != 1 {
		t.Fatalf("got %d comparison store startups, want one", opens)
	}
	fresh := openScaleServerTestStore(t, f.reader.config)
	if !bytes.Equal(after, f.installed(t, fresh)) {
		t.Fatal("comparison differs from a newly opened store")
	}
}

func scaleIssueUpdateNormalize(t *testing.T, value any, started time.Time) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	// Collaboration generations are generated IDs too.
	raw = scaleIssueUpdateCollaboration.ReplaceAll(raw, []byte("collab_generated"))
	return scaleTriageNormalize(t, json.RawMessage(raw), started)
}

// scaleIssueUpdateSorted orders concurrent publications by their
// normalized envelope; each envelope is still compared byte for byte.
func scaleIssueUpdateSorted(t *testing.T, items []json.RawMessage, started time.Time) []json.RawMessage {
	t.Helper()
	var normalized []string
	for _, item := range items {
		normalized = append(normalized, scaleIssueUpdateNormalize(t, item, started))
	}
	slices.Sort(normalized)
	result := []json.RawMessage{}
	for _, item := range normalized {
		result = append(result, json.RawMessage(item))
	}
	return result
}

func (f scaleIssueUpdateFixture) differential(t *testing.T, name string, call func(*server) *httptest.ResponseRecorder) []scaleIssueUpdateOutcome {
	t.Helper()
	warm, started := f.run(t, "warm", call)
	reloaded, reopenedAt := f.run(t, "reloaded", call)
	want, got := scaleIssueUpdateNormalize(t, warm, started), scaleIssueUpdateNormalize(t, reloaded, reopenedAt)
	if got != want {
		t.Fatalf("%s: reloaded outcome differs from warm: %s", name, policyFirstDifference(want, got))
	}
	return []scaleIssueUpdateOutcome{warm, reloaded}
}

func (f scaleIssueUpdateFixture) runCases(t *testing.T, cases []scaleIssueUpdateCase) {
	t.Helper()
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if test.issue == "" {
				test.issue = f.triage.ID
			}
			f.scaleTriageWriterFixture.prepare = f.prepare(test)
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			for _, source := range []string{"warm", "reloaded"} {
				t.Run(source, func(t *testing.T) {
					var head int64
					var before scaleIssueUpdateState
					got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						head = issueGoldenHead(t, service.store, f.data.Workspace.URLKey)
						before = f.state(t)
						service.authDisabled = test.authDisabled
						w := f.patch(service, test.user, test.key, firstNonEmpty(test.patchIdentifier, test.issue), test.body, test.stop)
						if w.Code != http.StatusOK && !reflect.DeepEqual(before, f.state(t)) {
							t.Fatal("refused issue PATCH changed SQL rows")
						}
						return w
					})
					if got.Code != test.code {
						t.Fatalf("status %d, want %d: %s", got.Code, test.code, got.Body)
					}
					if got.Code != http.StatusOK {
						f.checkIssueGoldenEvents(t, head, got)
						return
					}
					committed := f.checkIssueGoldenEvents(t, head, got, "issue.updated")[0]
					if committed.Event.AggregateID != test.issue {
						t.Fatalf("committed aggregate = %q, want %q", committed.Event.AggregateID, test.issue)
					}
					old := scaleTeamMoveIssue(t, scaleTeamMoveOutcome{State: before.scaleTeamMoveState}, test.issue)
					row := scaleTeamMoveIssue(t, scaleTeamMoveOutcome{State: got.State.scaleTeamMoveState}, test.issue)
					checkIssueFieldsPostimage(t, test, row, old, got.Body)
					if team, moving := test.body["teamId"].(string); moving && old.Team.ID != team {
						f.checkIssueMovePostimage(t, got, row, old)
					}
					if test.check != nil {
						test.check(t, got)
					}
				})
			}
		})
	}
}

func (f scaleIssueUpdateFixture) checkIssueMovePostimage(t *testing.T, got scaleIssueUpdateOutcome, row, old domain.Issue) {
	t.Helper()
	if !slices.Contains(row.PreviousIdentifiers, old.Identifier) || !slices.ContainsFunc(got.State.Aliases, func(alias []any) bool {
		return alias[0] == row.ID && alias[1] == strings.ToUpper(old.Identifier)
	}) {
		t.Fatalf("move lost the previous identifier %q in the issue or its alias rows", old.Identifier)
	}
	var installed struct{ Documents []domain.Document }
	if err := json.Unmarshal(got.Installed, &installed); err != nil {
		t.Fatal(err)
	}
	scoped := 0
	for _, document := range installed.Documents {
		if document.IssueID == row.ID {
			if document.IssueTeamID != row.Team.ID {
				t.Fatalf("attached document %s is scoped to %s, want %s", document.ID, document.IssueTeamID, row.Team.ID)
			}
			scoped++
		}
	}
	if row.ID == f.triage.ID && scoped == 0 {
		t.Fatal("move lost the attached documents")
	}
}

func (f scaleIssueUpdateFixture) runFieldGoldens(t *testing.T, cases []scaleIssueUpdateCase) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	jobs := func(t *testing.T) [][]any {
		return f.rows(t, `SELECT id,kind,data FROM post_commit_jobs WHERE workspace_key=? ORDER BY id`, workspace)
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if test.issue == "" {
				test.issue = f.triage.ID
			}
			requestID := firstNonEmpty(test.patchIdentifier, test.issue)
			f.scaleTriageWriterFixture.prepare = f.prepare(test)
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			for _, source := range []string{"warm", "reloaded"} {
				t.Run(source, func(t *testing.T) {
					var head int64
					var before domain.Issue
					var priorJobs [][]any
					got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						head = issueGoldenHead(t, service.store, workspace)
						priorJobs = jobs(t)
						if test.code == http.StatusOK {
							var err error
							before, err = service.store.IssueRecord(t.Context(), workspace, test.issue)
							if err != nil {
								t.Fatal(err)
							}
						}
						prior := f.state(t)
						w := f.patch(service, test.user, test.key, requestID, test.body, test.stop)
						if (test.code != http.StatusOK || test.name == "noop") && (!reflect.DeepEqual(prior, f.state(t)) || !reflect.DeepEqual(priorJobs, jobs(t))) {
							t.Fatalf("refused or unchanged issue PATCH wrote SQL rows (HTTP %d, want %d)", w.Code, test.code)
						}
						return w
					})
					if got.Code != test.code {
						t.Fatalf("PATCH returned %d, want %d: %s", got.Code, test.code, got.Body)
					}
					if test.code != http.StatusOK || test.name == "noop" {
						f.checkIssueGoldenEvents(t, head, got)
						return
					}
					committed := f.checkIssueGoldenEvents(t, head, got, "issue.updated")[0]
					row := scaleTeamMoveIssue(t, scaleTeamMoveOutcome{State: got.State.scaleTeamMoveState}, test.issue)
					checkIssueFieldsPostimage(t, test, row, before, got.Body)
					credential := ""
					if test.key != nil {
						credential = test.key.ID
					}
					var wantJobs []store.PostCommitJob
					if test.cyclePromotesTo == "" {
						wantJobs = append(wantJobs, store.PostCommitJob{Kind: store.PostCommitTriage, IDs: []string{row.ID}, UserID: test.user.ID, CredentialID: credential})
					}
					if row.DocumentContent != nil {
						previous := "document_content_" + row.ID
						if before.DocumentContent != nil {
							previous = before.DocumentContent.ID
						}
						wantJobs = append(wantJobs, store.PostCommitJob{Kind: store.PostCommitDiscard, IDs: []string{previous}})
						if updates, ok := test.body["documentUpdateIds"].([]string); ok {
							wantJobs = append(wantJobs, store.PostCommitJob{Kind: store.PostCommitCompact, Subject: row.DocumentContent.ID, IDs: updates})
						}
					}
					for i := range wantJobs {
						wantJobs[i].ID = fmt.Sprintf("%s_%04d", committed.Event.ID, i)
					}
					var newJobs []store.PostCommitJob
					progressJobs := map[string]bool{}
					for _, raw := range jobs(t) {
						if slices.ContainsFunc(priorJobs, func(prior []any) bool { return prior[0] == raw[0] }) {
							continue
						}
						var job store.PostCommitJob
						if err := json.Unmarshal([]byte(raw[2].(string)), &job); err != nil {
							t.Fatal(err)
						}
						job.ID, job.Kind = raw[0].(string), raw[1].(string)
						if job.Kind == store.PostCommitProjectProgress {
							if len(job.IDs) != 1 || job.Subject != committed.Event.ID {
								t.Fatal("invalid project progress job source")
							}
							id := job.IDs[0]
							if progressJobs[id] || id == "" || ((before.Project == nil || before.Project.ID != id) && (row.Project == nil || row.Project.ID != id)) {
								t.Fatal("duplicate or unrelated project progress job")
							}
							progressJobs[id] = true
							continue
						}
						newJobs = append(newJobs, job)
					}
					if !reflect.DeepEqual(newJobs, wantJobs) {
						t.Fatalf("committed jobs differ from the expected order or payloads: got %d, want %d", len(newJobs), len(wantJobs))
					}
				})
			}
		})
	}
}

func checkIssueFieldsPostimage(t *testing.T, test scaleIssueUpdateCase, row, before domain.Issue, body json.RawMessage) {
	t.Helper()
	var receipt domain.Issue
	if err := json.Unmarshal(body, &receipt); err != nil || receipt.ID != row.ID || receipt.Version != row.Version || row.Version != before.Version+1 {
		t.Fatal("field edit did not return the committed issue version", err)
	}
	if test.cyclePromotesTo != "" && (before.State.Type != "backlog" || row.State.ID != test.cyclePromotesTo || row.State.Type != "unstarted" ||
		receipt.State.ID != row.State.ID || row.TriagedAt == nil || row.StatusChangedAt == nil || row.SortOrder != before.SortOrder) {
		t.Fatalf("cycle assignment saved state %q, want %q with triage and status timestamps and the original rank", row.State.ID, test.cyclePromotesTo)
	}
	for field, value := range test.body {
		var actual any
		switch field {
		case "title":
			actual = row.Title
		case "priority":
			actual = row.Priority
		case "estimate":
			if row.Estimate != nil {
				actual = int(*row.Estimate)
			}
		case "dueDate":
			if row.DueDate != nil {
				actual = *row.DueDate
			}
		case "sortOrder":
			actual = row.SortOrder
		case "icon":
			actual = row.Icon
		case "description":
			actual = row.Description
		case "descriptionState":
			actual = row.DescriptionState
		case "descriptionData":
			if row.DocumentContent != nil {
				actual = row.DocumentContent.ContentData
			}
		case "assigneeId":
			if row.Assignee != nil {
				actual = row.Assignee.ID
			}
		case "projectId":
			actual = ""
			if row.Project != nil {
				actual = row.Project.ID
			}
		case "cycleId":
			if row.CycleID != nil {
				actual = *row.CycleID
			}
		case "stateId":
			actual = row.State.ID
		case "teamId":
			actual = row.Team.ID
		case "labelIds":
			actual = scaleTeamMoveLabelIDs(row)
			if test.labelOrder != nil {
				value = test.labelOrder
			}
		case "contentState", "documentUpdateIds", "expectedVersion":
			continue
		default:
			t.Fatal("missing postimage assertion for", field)
		}
		if !reflect.DeepEqual(notificationsJSON(t, actual), notificationsJSON(t, value)) {
			t.Fatalf("stored %s = %v, want %v", field, actual, value)
		}
	}
	if row.DocumentContent != nil {
		version := int64(1)
		if before.DocumentContent != nil {
			version += before.DocumentContent.Version
		}
		if row.DocumentContent.Version != version || row.DocumentContent.Content != row.Description || receipt.DocumentContent == nil || receipt.DocumentContent.ID != row.DocumentContent.ID {
			t.Fatal("description did not return the stored document generation and version")
		}
	}
}

func scaleIssueUpdateNotifications(outcome scaleIssueUpdateOutcome) map[string]bool {
	recipients := map[string]bool{}
	for _, row := range outcome.State.Content {
		if row[0] != "notification" {
			continue
		}
		var notification domain.Notification
		if json.Unmarshal([]byte(row[3].(string)), &notification) == nil {
			recipients[notification.RecipientID] = true
		}
	}
	return recipients
}

func TestScaleIssueUpdateFieldsGolden(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	owner, admin, member, guest, sub := f.data.Viewer, f.principals[1].user, f.principals[2].user, f.principals[3].user, f.principals[4].user
	selected := &domain.APIKey{ID: "m2-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}
	subscribe := func(issue *domain.Issue) {
		issue.SubscriberIDs = []string{admin.ID, member.ID, guest.ID, sub.ID, f.former.ID}
	}
	previousState := mentioningCollaborationState(f.former.ID)
	withState := func(issue *domain.Issue) {
		subscribe(issue)
		issue.DocumentContent = &domain.DocumentContent{ID: "document_content_" + issue.ID, Version: 2, Content: "Earlier", ContentState: previousState}
	}
	// The collaboration generator chooses a client ID. Replay the exact update
	// bytes in both bounded views.
	queuedEdit, err := base64.StdEncoding.DecodeString(mentioningCollaborationState(f.former.ID))
	if err != nil {
		t.Fatal(err)
	}
	queued := func(t *testing.T) {
		if _, err := f.repository.AppendDocumentCollaborationUpdate(t.Context(), f.data.Workspace.URLKey, store.DocumentCollaborationUpdate{
			ID: "iu-update-1", DocumentID: "document_content_" + f.triage.ID, ClientID: "iu-client", Data: queuedEdit, CreatedAt: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
	}
	editorState := func(ids ...string) string {
		raw, _ := json.Marshal(mentioningDocument("Editor ", ids...))
		return string(raw)
	}
	// The policy fixture uses a lowercase team key. Seed a canonical
	// identifier so this lookup is independent of the database collation.
	identifier := fmt.Sprintf("IUG-%d", f.triage.Number)
	f.runFieldGoldens(t, []scaleIssueUpdateCase{
		{name: "plain-fields", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"title": "Retitled", "priority": 2, "estimate": 5, "dueDate": "2026-12-01", "sortOrder": 7.5, "icon": "Bug"}},
		{name: "plain-fields-member", edit: subscribe, user: member, code: http.StatusOK, body: map[string]any{"title": "Member edit", "priority": 1}},
		{name: "noop", user: owner, code: http.StatusOK, body: map[string]any{"title": "Triage list bounded differential"}},
		{name: "description-markdown-mentions", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"description": "Ping @" + member.Name + " and @" + strings.ReplaceAll(admin.DisplayName, " ", "") + " and @" + f.former.Email}},
		{name: "description-data-mention", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"description": "Rich", "descriptionData": mentioningDocument("Rich ", member.ID, sub.ID)}},
		{name: "description-data-former-new", edit: subscribe, user: owner, code: http.StatusBadRequest,
			body: map[string]any{"description": "Rich", "descriptionData": mentioningDocument("Rich ", f.former.ID)}},
		{name: "description-state", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"descriptionState": editorState(member.ID)}},
		{name: "description-state-former-new", edit: subscribe, user: owner, code: http.StatusBadRequest,
			body: map[string]any{"descriptionState": editorState(f.former.ID)}},
		{name: "description-state-former-previous-state", edit: withState, user: owner, code: http.StatusOK,
			body: map[string]any{"descriptionState": editorState(f.former.ID, member.ID)}},
		{name: "description-state-former-queued-update", edit: subscribe, setup: queued, user: owner, code: http.StatusOK,
			body: map[string]any{"descriptionState": editorState(f.former.ID)}},
		{name: "description-and-state-with-document-updates", edit: withState, setup: queued, user: owner, code: http.StatusOK,
			body: map[string]any{"description": "Both", "descriptionState": editorState(member.ID), "documentUpdateIds": []string{"iu-update-1"}}},
		{name: "description-state-invalid-json", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"descriptionState": "{not json"}},
		{name: "assignee-member", edit: subscribe, user: owner, code: http.StatusOK, body: map[string]any{"assigneeId": member.ID}},
		{name: "assignee-outside-workspace", user: owner, code: http.StatusForbidden, body: map[string]any{"assigneeId": "iu-nobody"}},
		{name: "assignee-former", user: owner, code: http.StatusBadRequest, body: map[string]any{"assigneeId": f.former.ID}},
		{name: "assignee-guest-sees-team", user: guest, code: http.StatusOK, body: map[string]any{"assigneeId": member.ID}},
		{name: "subscribers-with-former", user: owner, code: http.StatusBadRequest, body: map[string]any{"subscriberIds": []string{member.ID, f.former.ID}}},
		{name: "project-valid", edit: subscribe, user: owner, code: http.StatusOK, body: map[string]any{"projectId": "triage-p-public"}},
		{name: "project-private-member", user: member, code: http.StatusForbidden, body: map[string]any{"projectId": "triage-p-private"}},
		{name: "project-missing", user: owner, code: http.StatusForbidden, body: map[string]any{"projectId": "iu-missing-project"}},
		{name: "project-selected-key-outside", user: owner, key: selected, code: http.StatusForbidden, body: map[string]any{"projectId": "triage-p-private"}},
		{name: "project-selected-key-inside", user: owner, key: selected, code: http.StatusOK, body: map[string]any{"projectId": "triage-p-public"}},
		{name: "project-clear", opts: scaleTeamMoveOptions{project: "triage-p-public"}, user: owner, code: http.StatusOK, body: map[string]any{"projectId": ""}},
		{name: "cycle-valid", edit: subscribe, user: member, code: http.StatusOK, cyclePromotesTo: "state_todo", body: map[string]any{"cycleId": "iu-cycle-public"}},
		{name: "cycle-private-member", user: member, code: http.StatusForbidden, body: map[string]any{"cycleId": "iu-cycle-private"}},
		{name: "cycle-private-admin-member", user: admin, code: http.StatusBadRequest, body: map[string]any{"cycleId": "iu-cycle-private"}},
		{name: "cycle-missing", user: owner, code: http.StatusForbidden, body: map[string]any{"cycleId": "iu-missing-cycle"}},
		{name: "cycle-other-team", user: owner, code: http.StatusBadRequest, body: map[string]any{"cycleId": "iu-cycle-parent"}},
		{name: "cycle-selected-key", user: owner, key: selected, code: http.StatusOK, cyclePromotesTo: "state_todo", body: map[string]any{"cycleId": "iu-cycle-public"}},
		{name: "labels", edit: subscribe, user: owner, code: http.StatusOK, body: map[string]any{"labelIds": []string{"triage-l-public", "tm-l-area"}}},
		{name: "state-with-family", edit: subscribe, user: owner, code: http.StatusOK, body: map[string]any{"stateId": f.triage.State.ID, "priority": 3}},
		{name: "parent", user: owner, code: http.StatusForbidden, body: map[string]any{"parentId": f.hidden.ID}},
		{name: "guest-edit", user: guest, code: http.StatusOK, body: map[string]any{"title": "Guest edit"}},
		{name: "outsider-private-issue", user: member, issue: f.hidden.ID, code: http.StatusNotFound, body: map[string]any{"title": "Hidden edit"}},
		{name: "selected-key-edit", user: owner, key: selected, code: http.StatusOK, body: map[string]any{"title": "Key edit"}},
		{name: "expected-version", user: owner, code: http.StatusOK, body: map[string]any{"title": "Versioned", "expectedVersion": 1}},
		{name: "expected-document-version-conflict", user: owner, code: http.StatusConflict, body: map[string]any{"description": "Stale", "expectedDocumentVersion": 7}},
		{name: "cancelled", user: owner, stop: true, code: http.StatusRequestTimeout, body: map[string]any{"title": "Cancelled"}},
		{name: "missing-issue", user: owner, issue: "iu-missing-issue", code: http.StatusNotFound, body: map[string]any{"title": "Missing"}},
		{name: "by-identifier", edit: func(issue *domain.Issue) { issue.Identifier = identifier }, user: owner, patchIdentifier: identifier, code: http.StatusOK,
			body: map[string]any{"title": "By identifier"}},
	})
}

func TestScaleIssueUpdateTeamMoveOutcomes(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	owner, admin, member, guest, sub := f.data.Viewer, f.principals[1].user, f.principals[2].user, f.principals[3].user, f.principals[4].user
	selected := &domain.APIKey{ID: "m2-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}
	subscribe := func(issue *domain.Issue) {
		issue.SubscriberIDs = []string{owner.ID, admin.ID, member.ID, guest.ID, sub.ID, f.former.ID}
		issue.Assignee = &member
	}
	onTriage := func(t *testing.T) {
		if err := f.repository.SetTeamMembership(t.Context(), f.data.Workspace.ID, "tm-triage", owner.ID, "member", true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.repository.SetTeamMembership(context.Background(), f.data.Workspace.ID, "tm-triage", owner.ID, "member", false); err != nil {
				t.Error(err)
			}
		})
	}
	// The destination's SLA rule wins over a workspace rule whose overdue
	// SLA the issue holds: no breach is recorded for the moved issue.
	sla := func(t *testing.T) {
		due := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.issue_update_sla", "", nil, func(data *domain.Bootstrap) error {
			data.Settings["sla"] = map[string]any{"enabled": true}
			data.SLARules = append(data.SLARules,
				domain.SLARule{ID: "iu-sla-parent", Name: "Parent", Enabled: true, TeamIDs: []string{"tm-parent"}, TargetMinutes: 60},
				domain.SLARule{ID: "iu-sla-workspace", Name: "Workspace", Enabled: true, TargetMinutes: 60})
			data.IssueSLAs = append(data.IssueSLAs, domain.IssueSLA{ID: "iu-issue-sla", IssueID: f.triage.ID, RuleID: "iu-sla-workspace", StartedAt: due.Add(-time.Hour), DueAt: due, Status: "active"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	breaches := func(want bool) func(*testing.T, scaleIssueUpdateOutcome) {
		return func(t *testing.T, outcome scaleIssueUpdateOutcome) {
			found := false
			for _, row := range outcome.State.Content {
				found = found || row[0] == "activity" && strings.Contains(row[3].(string), `"issue.sla_breached"`)
			}
			if found != want {
				t.Fatalf("SLA breach recorded %t, want %t", found, want)
			}
		}
	}
	cases := []scaleIssueUpdateCase{
		{name: "sla-destination-rule", edit: subscribe, setup: sla, user: owner, code: http.StatusOK, body: map[string]any{"teamId": "tm-parent"}, check: breaches(false)},
		{name: "sla-same-team-breach", edit: subscribe, setup: sla, user: owner, code: http.StatusOK, body: map[string]any{"title": "Breached"}, check: breaches(true)},
		{name: "parent-team-incompatible-project", opts: scaleTeamMoveOptions{project: "triage-p-public"}, edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-parent"}},
		{name: "sub-team-compatible-project", opts: scaleTeamMoveOptions{project: "tm-p-cross"}, edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-sub"}},
		{name: "team-without-settings-or-labels", edit: subscribe, user: owner, code: http.StatusOK, body: map[string]any{"teamId": "tm-bare"}},
		{name: "triage-target-viewer-outside", opts: scaleTeamMoveOptions{triageTarget: true}, edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-triage"}},
		{name: "triage-target-viewer-on-team", opts: scaleTeamMoveOptions{triageTarget: true}, edit: subscribe, setup: onTriage, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-triage"}},
		{name: "merged-update-activity", opts: scaleTeamMoveOptions{mergeAt: time.Now().UTC(), project: "triage-p-public"}, edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-parent"}},
		{name: "move-with-state-labels-cycle", edit: subscribe, user: owner, code: http.StatusOK, labelOrder: []string{"tm-l-shared", "tm-l-parent-bug"},
			body: map[string]any{"teamId": "tm-parent", "stateId": "tmp-started", "labelIds": []string{"tm-l-parent-bug", "tm-l-shared"}, "cycleId": "iu-cycle-parent", "title": "Moved and edited"}},
		{name: "move-with-description", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-parent", "description": "Moved @" + member.Name}},
		{name: "move-with-description-state", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-parent", "descriptionState": `{"type":"doc","content":[]}`}},
		{name: "move-into-private-by-member", edit: subscribe, user: admin, code: http.StatusOK, body: map[string]any{"teamId": f.private}},
		{name: "move-into-private-sub-team", edit: subscribe, user: sub, code: http.StatusForbidden, body: map[string]any{"teamId": f.child}},
		{name: "move-into-private-by-outsider", edit: subscribe, user: owner, code: http.StatusForbidden, body: map[string]any{"teamId": f.private}},
		{name: "move-by-member", edit: subscribe, user: member, code: http.StatusOK, body: map[string]any{"teamId": "tm-parent"}},
		{name: "move-by-guest", user: guest, code: http.StatusForbidden, body: map[string]any{"teamId": "tm-parent"}},
		{name: "move-selected-key", user: owner, key: selected, code: http.StatusForbidden, body: map[string]any{"teamId": "tm-parent"}},
		{name: "move-ghost-team", user: owner, code: http.StatusForbidden, body: map[string]any{"teamId": "iu-ghost-team"}},
		{name: "same-team", edit: subscribe, user: owner, code: http.StatusOK, body: map[string]any{"teamId": f.public, "title": "Same team"}},
		{name: "move-with-family-state", edit: subscribe, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-parent", "stateId": "tmp-done"}},
		{name: "move-the-child", user: owner, issue: f.visible.ID, code: http.StatusOK, body: map[string]any{"teamId": "tm-parent"}},
		{name: "move-cancelled", user: owner, stop: true, code: http.StatusRequestTimeout, body: map[string]any{"teamId": "tm-parent"}},
	}
	f.runCases(t, cases)
	f.runCases(t, []scaleIssueUpdateCase{{
		name: "private-move-audience", edit: subscribe, user: admin, code: http.StatusOK, body: map[string]any{"teamId": f.private},
		check: func(t *testing.T, got scaleIssueUpdateOutcome) {
			recipients := scaleIssueUpdateNotifications(got)
			if recipients[guest.ID] || recipients[f.former.ID] || !recipients[sub.ID] {
				t.Fatalf("private move audience %v", recipients)
			}
		},
	}})
}

// A CRDT snapshot keeps the bounded writer's coverage boundary: the write
// is refused before any change, with a typed error. Cancellation writes
// nothing on either replica.
func TestScaleIssueUpdateStoreBoundaries(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	state := mentioningCollaborationState(f.principals[2].user.ID)
	f.runCases(t, []scaleIssueUpdateCase{
		{name: "content-state", user: f.data.Viewer, issue: f.triage.ID, body: map[string]any{"contentState": state}, code: http.StatusOK},
	})
	team := "tm-parent"
	for _, source := range []string{"warm", "reloaded"} {
		service := f.reset(t, source)
		before := f.state(t)
		head := issueGoldenHead(t, service.store, f.data.Workspace.URLKey)
		ctx, cancel := context.WithCancel(store.WithIssueRenumbering(store.ContextWithActor(t.Context(), f.data.Viewer)))
		cancel()
		_, err := service.store.UpdateIssueRecord(ctx, f.data.Workspace.URLKey, f.triage.ID, nil,
			store.IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &team}}, func(*domain.Bootstrap, *domain.Issue) error {
				t.Fatal("callback ran")
				return nil
			})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: cancelled move returned %v", source, err)
		}
		if after := f.state(t); !reflect.DeepEqual(before, after) || service.store.MetadataWorkUsedForTesting() != 0 ||
			issueGoldenHead(t, service.store, f.data.Workspace.URLKey) != head {
			t.Fatalf("%s: cancelled move changed state or retained work", source)
		}
	}
}

// The stale-close and archive automation passes an untyped payload: its
// state change, activity and subscriber notifications, the closed issue's
// project progress and the archive read the same closure as a typed update.
func TestScaleIssueUpdateSchedulerOutcomes(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	owner, admin, member, guest := f.data.Viewer, f.principals[1].user, f.principals[2].user, f.principals[3].user
	old := time.Date(2026, 1, 5, 6, 7, 8, 0, time.UTC)
	settings := func(stale bool) func(*testing.T) {
		return func(t *testing.T) {
			const cancelState = "iu-stale-canceled"
			workspace := f.data.Workspace.URLKey
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.issue_update_automation", "", nil, func(data *domain.Bootstrap) error {
				if stateForTeam(data, f.public, cancelState) == nil {
					data.States = append(data.States, domain.WorkflowState{ID: cancelState, TeamID: f.public, Name: "Canceled", Type: "canceled"})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// The archive candidate: the completed sub-issue.
			id := f.visible.ID
			if err := f.repository.MutateWorkspace(store.WithIssueRecordMutations(workspaceFixtureContext(t.Context()), id), workspace, "scale_p21.issue_update_archive", id, nil, func(data *domain.Bootstrap) error {
				issue, err := issueByID(data, id)
				if err != nil {
					return err
				}
				issue.State = domain.WorkflowState{ID: "state_done", Name: "Done", Type: "completed"}
				issue.CompletedAt, issue.UpdatedAt = &old, old
				issue.SubscriberIDs = []string{owner.ID, member.ID}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.seedPublicTeamSettings(t, func(team *domain.TeamSettings) {
				team.AutoCloseStale, team.StaleMonths, team.AutoArchiveMonths, team.StaleStatusID = stale, 1, 1, cancelState
			})
		}
	}
	stale := func(issue *domain.Issue) {
		issue.UpdatedAt = old
		issue.Priority = 2
		issue.SubscriberIDs = []string{owner.ID, admin.ID, member.ID, guest.ID, f.former.ID}
		issue.Assignee = &member
	}
	for _, test := range []scaleIssueUpdateCase{
		{name: "stale-close-and-archive", opts: scaleTeamMoveOptions{project: "triage-p-public"}, edit: stale, setup: settings(true)},
		{name: "archive-only", edit: stale, setup: settings(false)},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.issue = f.triage.ID
			f.scaleTriageWriterFixture.prepare = f.prepare(test)
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			now := time.Now().UTC()
			for _, source := range []string{"warm", "reloaded"} {
				t.Run(source, func(t *testing.T) {
					var head int64
					got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						workspace := f.data.Workspace.URLKey
						head = issueGoldenHead(t, service.store, workspace)
						read, found, err := service.store.BeginTeamMaintenanceRead(t.Context(), workspace)
						if err != nil || !found {
							t.Fatalf("scheduler preimage found=%t, err=%v", found, err)
						}
						automation := read.Data.TeamSettings[f.public]
						read.Close()
						if automation.AutoCloseStale != (test.name == "stale-close-and-archive") || automation.StaleMonths != 1 || automation.AutoArchiveMonths != 1 {
							t.Fatalf("installed scheduler settings: close=%t, age=%d, archive=%d", automation.AutoCloseStale, automation.StaleMonths, automation.AutoArchiveMonths)
						}
						if automation.AutoCloseStale {
							page, err := service.store.QueryIssueRecords(t.Context(), store.IssueRecordQuery{Workspace: workspace, TeamIDs: []string{f.public}, Limit: 100, Sort: "updatedAt", Direction: "asc", Filter: store.IssueFilter{And: []store.IssueFilter{
								{Field: "statusType", Operator: "isNot", Values: []string{"completed", "canceled"}},
								{Field: "updatedAt", Operator: "before", Values: []string{now.AddDate(0, -1, 0).Format(time.RFC3339)}},
							}}})
							if err != nil || !slices.ContainsFunc(page.Items, func(issue domain.Issue) bool { return issue.ID == f.triage.ID }) {
								t.Fatalf("stale candidate missing from the index, err=%v", err)
							}
						}
						if err := service.maintainTeamSettings(t.Context(), workspace, now); err != nil {
							t.Fatal(err)
						}
						return nil
					})
					state := scaleTeamMoveOutcome{State: got.State.scaleTeamMoveState}
					stale := scaleTeamMoveIssue(t, state, f.triage.ID)
					archived := scaleTeamMoveIssue(t, state, f.visible.ID)
					want := []string{f.visible.ID}
					if test.name == "stale-close-and-archive" {
						want = []string{f.triage.ID, f.visible.ID}
						if !stale.AutoClosed || stale.State.ID != "iu-stale-canceled" || stale.AutoClosedAt == nil || !stale.AutoClosedAt.Equal(now) {
							t.Fatalf("stale issue closed=%t, state=%s, timestamp=%v, updated=%v, archived=%v, events=%d", stale.AutoClosed, stale.State.ID, stale.AutoClosedAt, stale.UpdatedAt, stale.ArchivedAt, len(got.State.Events))
						}
						recipients := scaleIssueUpdateNotifications(got)
						if !recipients[member.ID] || recipients[f.former.ID] {
							t.Fatalf("stale close recipients = %v", recipients)
						}
					} else if stale.AutoClosed {
						t.Fatal("archive-only schedule closed a stale issue")
					}
					if archived.ArchivedAt == nil || !archived.ArchivedAt.Equal(now) {
						t.Fatal("archive timestamp was not persisted")
					}
					events := f.checkIssueGoldenEvents(t, head, got, slices.Repeat([]string{"issue.updated"}, len(want))...)
					for i, id := range want {
						if events[i].Event.AggregateID != id {
							t.Fatalf("scheduled event %d = %s, want %s", i, events[i].Event.AggregateID, id)
						}
					}
				})
			}
		})
	}
}

// Concurrent updates serialize in one of the two possible commit orders.
func TestScaleIssueUpdateConcurrentSameIssue(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	owner, admin, member := f.data.Viewer, f.principals[1].user, f.principals[2].user
	// The triage run after each response reads the issue as the other
	// write left it; this test compares the writers alone.
	triageOff := func(t *testing.T) {
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.issue_update_triage_off", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = false
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	test := scaleIssueUpdateCase{issue: f.triage.ID, opts: scaleTeamMoveOptions{project: "tm-p-cross"}, setup: triageOff, edit: func(issue *domain.Issue) {
		issue.SubscriberIDs = []string{member.ID}
	}}
	f.scaleTriageWriterFixture.prepare = f.prepare(test)
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	first := func(service *server) *httptest.ResponseRecorder {
		return f.patch(service, owner, nil, f.triage.ID, map[string]any{"teamId": "tm-parent", "title": "Moved concurrently"}, false)
	}
	second := func(service *server) *httptest.ResponseRecorder {
		return f.patch(service, admin, nil, f.triage.ID, map[string]any{"priority": 1, "description": "Concurrent @" + member.Name}, false)
	}
	expected := map[string]bool{}
	for _, order := range [][2]func(*server) *httptest.ResponseRecorder{{first, second}, {second, first}} {
		got, started := f.run(t, "warm", func(service *server) *httptest.ResponseRecorder {
			for _, call := range order {
				if w := call(service); w.Code != http.StatusOK {
					t.Fatalf("sequential update: %d %s", w.Code, w.Body.String())
				}
			}
			return nil
		})
		got.Webhooks, got.Realtime = scaleIssueUpdateSorted(t, got.Webhooks, started), scaleIssueUpdateSorted(t, got.Realtime, started)
		expected[scaleIssueUpdateNormalize(t, got, started)] = true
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
					t.Errorf("concurrent updates failed: %v", codes)
				}
				return nil
			})
			got.Webhooks, got.Realtime = scaleIssueUpdateSorted(t, got.Webhooks, started), scaleIssueUpdateSorted(t, got.Realtime, started)
			if state := scaleIssueUpdateNormalize(t, got, started); !expected[state] {
				if dir := os.Getenv("FLOW_ISSUE_UPDATE_DUMP"); dir != "" {
					index := 0
					for item := range expected {
						_ = os.WriteFile(dir+"/concurrent-sequential-"+string(rune('a'+index))+".json", []byte(item), 0o600)
						index++
					}
					_ = os.WriteFile(dir+"/concurrent-"+source+".json", []byte(state), 0o600)
				}
				t.Fatalf("%s attempt %d: concurrent updates match neither sequential order", source, attempt)
			}
		}
	}
}

// A workspace whose labels and documents are stored inline (duplicate
// IDs): a move remaps labels by first match and re-derives every copy of
// the attached documents' scope, persisting the inline fields exactly.
func TestScaleIssueUpdateInlineCollections(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	owner, member := f.data.Viewer, f.principals[2].user
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	inline := func(t *testing.T) {
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.issue_update_inline", "", nil, func(data *domain.Bootstrap) error {
			// Duplicate IDs keep both fields inline.
			data.Labels = append(data.Labels,
				domain.IssueLabel{ID: "iu-dup-label", Name: "crash", Scope: "tm-parent", CreatedAt: at},
				domain.IssueLabel{ID: "iu-dup-label", Name: "Crash copy", Scope: "tm-parent", CreatedAt: at})
			for index := range data.Documents {
				if data.Documents[index].ID == "tm-doc-b" {
					data.Documents = append(data.Documents, data.Documents[index])
					break
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"labels", "documents"} {
			if rows := f.rows(t, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='`+field+`'`, f.data.Workspace.URLKey); len(rows) != 0 {
				t.Fatalf("%s not stored inline: %d rows", field, len(rows))
			}
		}
	}
	f.runCases(t, []scaleIssueUpdateCase{
		{name: "inline-move", edit: func(issue *domain.Issue) { issue.SubscriberIDs = []string{member.ID} }, setup: inline, user: owner, code: http.StatusOK,
			body: map[string]any{"teamId": "tm-parent"}},
		{name: "inline-plain", setup: inline, user: owner, code: http.StatusOK, body: map[string]any{"title": "Inline plain"}},
	})
}

// Without authentication the destination checks read the complete
// unprojected workspace: the bounded handler looks the IDs up in the
// installed collections.
func TestScaleIssueUpdateWithoutAuthOutcomes(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	owner, member := f.data.Viewer, f.principals[2].user
	cases := []scaleIssueUpdateCase{
		{name: "private-project", body: map[string]any{"projectId": "triage-p-private"}, code: http.StatusOK},
		{name: "missing-project", body: map[string]any{"projectId": "iu-missing-project"}, code: http.StatusForbidden},
		{name: "private-cycle", body: map[string]any{"cycleId": "iu-cycle-private"}, code: http.StatusBadRequest},
		{name: "missing-cycle", body: map[string]any{"cycleId": "iu-missing-cycle"}, code: http.StatusForbidden},
		{name: "assignee", body: map[string]any{"assigneeId": member.ID}, code: http.StatusOK},
		{name: "missing-assignee", body: map[string]any{"assigneeId": "iu-nobody"}, code: http.StatusForbidden},
		{name: "former-assignee", body: map[string]any{"assigneeId": f.former.ID}, code: http.StatusBadRequest},
		{name: "move-private", body: map[string]any{"teamId": f.private}, code: http.StatusOK},
		{name: "move-parent-with-cycle", body: map[string]any{"teamId": "tm-parent", "cycleId": "iu-cycle-parent"}, code: http.StatusOK},
	}
	for i := range cases {
		cases[i].user, cases[i].authDisabled = owner, true
	}
	f.runCases(t, cases)
}
