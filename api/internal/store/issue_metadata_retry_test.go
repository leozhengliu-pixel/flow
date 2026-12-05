package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type issueMetadataRetryCallback struct {
	Team      string
	Version   int64
	Documents []domain.Document
}

func refreshFrame() string {
	var callers [40]uintptr
	count := runtime.Callers(2, callers[:])
	frames := runtime.CallersFrames(callers[:count])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "refreshConflictedLogicalMetadata") {
			return "logical"
		}
		if strings.Contains(frame.Function, "refreshMetadataRecords") {
			return "literal"
		}
		if !more {
			return ""
		}
	}
}

func issueMetadataRetryNormalized(t *testing.T, value any, replacements map[string]string) any {
	t.Helper()
	// SQL drivers expose complete JSON records as []byte. Decode them as
	// JSON values so only explicitly validated generated clocks/IDs change.
	var prepare func(any) any
	prepare = func(value any) any {
		switch value := value.(type) {
		case []byte:
			if json.Valid(value) {
				return json.RawMessage(value)
			}
			return string(value)
		case []any:
			result := make([]any, len(value))
			for i, item := range value {
				result[i] = prepare(item)
			}
			return result
		case map[string][][]any:
			result := map[string]any{}
			for key, rows := range value {
				items := make([]any, len(rows))
				for i, row := range rows {
					items[i] = prepare(row)
				}
				result[key] = items
			}
			return result
		case map[string]any:
			result := map[string]any{}
			for key, item := range value {
				result[key] = prepare(item)
			}
			return result
		default:
			return value
		}
	}
	raw, err := json.Marshal(prepare(value))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	var visit func(any) any
	visit = func(value any) any {
		switch value := value.(type) {
		case string:
			if replacement, found := replacements[value]; found {
				return replacement
			}
		case []any:
			for index := range value {
				value[index] = visit(value[index])
			}
		case map[string]any:
			for key := range value {
				value[key] = visit(value[key])
			}
		}
		return value
	}
	return visit(decoded)
}

func TestIssueMetadataConflictRetryGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for driver, pair := range peerStoreSets(t) {
		t.Run(driver, func(t *testing.T) {
			peer, owner := pair[0], pair[1]
			user, token, err := peer.Register(t.Context(), "SW239 owner", idgen.New("sw239-")+"@example.test", "sw239-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			if err := peer.VerifyEmail(t.Context(), token); err != nil {
				t.Fatal(err)
			}
			data, err := peer.CreateWorkspace(ContextWithActor(t.Context(), user), "SW239 owned", idgen.New("sw239-workspace-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			workspace := data.Workspace.URLKey
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := peer.DeleteWorkspace(ctx, workspace); err != nil {
					t.Error(err)
				}
				if err := peer.EraseAccount(ctx, user.ID); err != nil {
					t.Error(err)
				}
			})
			at := time.Date(2026, 11, 16, 12, 13, 14, 123456789, time.UTC)
			destination := domain.Team{ID: "sw239-destination", Key: "SW239D", Name: "Destination"}
			peerTeam := domain.Team{ID: "sw239-peer-team", Key: "SW239P", Name: "Peer attachment"}
			destinationState := domain.WorkflowState{ID: "sw239-destination-state", TeamID: destination.ID, Name: "Started", Type: "started"}
			peerState := domain.WorkflowState{ID: "sw239-peer-state", TeamID: peerTeam.ID, Name: "Started", Type: "started"}
			issue := domain.Issue{
				ID: "sw239-moving-issue", Identifier: "SW239-1", Number: 1, Version: 1,
				Title: "Before", Team: data.Teams[0], State: data.States[0], Creator: user,
				CreatedAt: at, UpdatedAt: at,
			}
			other := issue
			other.ID, other.Identifier, other.Number = "sw239-other-issue", "SW239P-2", 2
			other.Team, other.State = peerTeam, peerState
			document := domain.Document{
				ID: "sw239-document", SlugID: "sw239-document", Title: "Attached",
				Content: strings.Repeat("retained peer document <>& ", 256),
				Creator: user, IssueID: issue.ID, IssueTeamID: issue.Team.ID,
				InheritedTeamIDs: []string{issue.Team.ID}, TeamIDs: []string{}, ProjectIDs: []string{},
				CreatedAt: at, UpdatedAt: at,
			}
			t.Run("bounded", func(t *testing.T) {
				if err := peer.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				if err := peer.MutateWorkspace(t.Context(), workspace, "scale_p21.sw239_seed", "", nil, func(current *domain.Bootstrap) error {
					for _, team := range []domain.Team{destination, peerTeam} {
						if !slices.ContainsFunc(current.Teams, func(item domain.Team) bool { return item.ID == team.ID }) {
							current.Teams = append(current.Teams, team)
						}
					}
					for _, state := range []domain.WorkflowState{destinationState, peerState} {
						if !slices.ContainsFunc(current.States, func(item domain.WorkflowState) bool { return item.ID == state.ID }) {
							current.States = append(current.States, state)
						}
					}
					current.Issues = slices.DeleteFunc(current.Issues, func(item domain.Issue) bool { return item.ID == issue.ID || item.ID == other.ID })
					current.Issues = append(current.Issues, issue, other)
					current.Documents = []domain.Document{document}
					current.Projects = []domain.Project{{ID: "sw239-unchanged-project", Name: "Unchanged", Description: strings.Repeat("unrelated body ", 1000), CreatedAt: at, UpdatedAt: at}}
					current.Activities[issue.ID], current.Comments[issue.ID] = []domain.ActivityEvent{}, []domain.Comment{}
					current.Notifications, current.NotificationDeliveries = []domain.Notification{}, []domain.NotificationDelivery{}
					current.Webhooks = []domain.Webhook{{ID: "sw239-hook", URL: "https://example.invalid/sw239", Enabled: true}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := owner.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				initial, err := owner.IssueRecord(t.Context(), workspace, issue.ID)
				if err != nil {
					t.Fatal(err)
				}
				if initial.Version != issue.Version || initial.Team.ID != issue.Team.ID {
					t.Fatal("literal fixture reset changed the measured issue preimage", initial.Version, initial.Team.ID)
				}
				source, err := owner.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				defer source.releaseMetadataLogicalSources()
				// Reuse the existing real-conflict fixture's stale-copy
				// interleave. The supported peer producer reattaches this
				// document while the measured source retains its old owner.
				metadataEdit(t, peer, workspace, "document.permissions_updated", document.ID, func(current *domain.Bootstrap) error {
					for index := range current.Documents {
						if current.Documents[index].ID == document.ID {
							current.Documents[index].IssueID = other.ID
							current.Documents[index].IssueTeamID = peerTeam.ID
							current.Documents[index].InheritedTeamIDs = []string{peerTeam.ID}
							current.Documents[index].UpdatedAt = at.Add(time.Hour)
						}
					}
					return nil
				})
				canonicalBefore := metadataImage(t, peer.db, workspace)
				businessBefore := businessRows(t, source, workspace, issue.ID)
				indexesBefore := legacyDiscussionWriteIndexes(t, source, workspace)
				// Require the real rebase algorithm's exact conflict key
				// without committing anything or manufacturing an error.
				stale, found := owner.storedWorkspace(workspace)
				if !found {
					t.Fatal("stale owner missing")
				}
				before, after := cloneCallbackInput(stale), cloneCallbackInput(stale)
				for index := range after.Documents {
					if after.Documents[index].ID == document.ID {
						after.Documents[index].IssueTeamID = destination.ID
						after.Documents[index].InheritedTeamIDs = []string{destination.ID}
					}
				}
				moved := initial
				moved.Team, moved.State = destination, destinationState
				probe, err := owner.db.BeginTx(t.Context(), owner.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				conflict := owner.rebaseIssueMetadata(t.Context(), probe, workspace, &before, &after, []domain.Issue{initial}, []domain.Issue{moved})
				keys, typed := conflictedMetadataKeys(conflict)
				if err := probe.Rollback(); err != nil {
					t.Fatal(err)
				}
				if !errors.Is(conflict, ErrConcurrentWrite) || !typed || !reflect.DeepEqual(keys, []metadataRecordKey{{"documents", document.ID}}) {
					t.Fatal("fixture did not create the real keyed document conflict", keys, conflict)
				}
				beforeEvents := eventIDs(t, source, workspace)
				release, err := source.HoldMetadataWorkForTesting(source.MetadataWorkLimitForTesting() - 31<<20)
				if err != nil {
					t.Fatal("could not hold the conflict refresh budget")
				}
				err = source.refreshConflictedLogicalMetadata(t.Context(), workspace)(conflict)
				release()
				if !MetadataWorkContended(err) || len(newEvents(t, source, workspace, beforeEvents)) != 0 {
					t.Fatal("held conflict refresh did not refuse as contention without writing")
				}
				var callbacks []issueMetadataRetryCallback
				var literalRefresh, logicalRefresh atomic.Int32
				ctx := WithSQLStatementObserver(t.Context(), func(query string) {
					if strings.HasPrefix(query, "SELECT record_key") {
						switch refreshFrame() {
						case "literal":
							literalRefresh.Add(1)
						case "logical":
							logicalRefresh.Add(1)
						}
					}
				})
				var publicationMu sync.Mutex
				var webhooks []domain.DomainEvent
				var realtime []domain.RealtimeEvent
				var publicationOrder []string
				source.SetWebhookSink(func(_ string, event domain.DomainEvent) {
					publicationMu.Lock()
					defer publicationMu.Unlock()
					webhooks = append(webhooks, event)
					publicationOrder = append(publicationOrder, "webhook")
				})
				source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
					publicationMu.Lock()
					defer publicationMu.Unlock()
					realtime = append(realtime, event)
					publicationOrder = append(publicationOrder, "realtime")
				})
				defer source.SetWebhookSink(nil)
				defer source.SetRealtimeSink(nil)
				priorEvents := eventIDs(t, source, workspace)
				started := time.Now().UTC()
				result, err := source.UpdateIssueRecord(ctx, workspace, issue.ID, &initial.Version,
					IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &destination.ID, StateID: &destinationState.ID}},
					func(current *domain.Bootstrap, target *domain.Issue) error {
						capture := issueMetadataRetryCallback{Team: target.Team.ID, Version: target.Version}
						for index := range current.Documents {
							if current.Documents[index].IssueID == target.ID {
								capture.Documents = append(capture.Documents, current.Documents[index])
								current.Documents[index].IssueTeamID = destination.ID
								current.Documents[index].InheritedTeamIDs = []string{destination.ID}
							}
						}
						callbacks = append(callbacks, capture)
						target.Team, target.State = destination, destinationState
						target.Title = "Retried committed move"
						return nil
					})
				finished := time.Now().UTC()
				if err != nil || len(callbacks) != 2 || len(callbacks[0].Documents) != 1 || len(callbacks[1].Documents) != 0 {
					var counts []int
					for _, callback := range callbacks {
						counts = append(counts, len(callback.Documents))
					}
					t.Fatal("required actual conflict retry success changed", len(callbacks), counts, err)
				}
				if result.Version != initial.Version+1 || result.Team.ID != destination.ID || result.State.ID != destinationState.ID ||
					result.Title != "Retried committed move" ||
					result.UpdatedAt.Before(started) || result.UpdatedAt.After(finished) {
					t.Fatal("retry committed more than once or returned the wrong issue", result)
				}
				if logicalRefresh.Load() != 1 || literalRefresh.Load() != 0 {
					t.Fatal("actual UPDATE did not select the keyed refresher", literalRefresh.Load(), logicalRefresh.Load())
				}
				// The test never calls a refresh function: the query above
				// can run only after the production retry callback accepts
				// the actual metadataConflictError and its key set.
				resident, _ := source.storedWorkspace(workspace)
				if len(resident.Documents) != 0 || len(resident.Projects) != 0 ||
					source.WorkspaceMetadataDecodes() != 0 || source.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("logical retry hydrated resident records or retained work")
				}
				documents := scaleIssueNative(t, source, workspace, "documents").([]domain.Document)
				if len(documents) != 1 || documents[0].IssueID != other.ID || documents[0].IssueTeamID != peerTeam.ID ||
					documents[0].Content != document.Content {
					t.Fatal("retry overwrote the committed peer attachment or body", len(documents))
				}
				metadata := metadataImage(t, source.db, workspace)
				if !reflect.DeepEqual(metadata, canonicalBefore) {
					t.Fatal("retry changed canonical metadata after peer reattachment")
				}
				business := businessRows(t, source, workspace, issue.ID)
				var committed domain.Issue
				if err := json.Unmarshal(business.Issue, &committed); err != nil {
					t.Fatal(err)
				}
				normalizeIssueRecord(&committed)
				if business.IssueVersion != result.Version || !reflect.DeepEqual(discussionWriterJSON(t, committed), discussionWriterJSON(t, result)) {
					t.Fatal("retry response differs from the committed issue row", business.IssueVersion, result.Version)
				}
				withoutHistory := func(rows []any) []any {
					return slices.DeleteFunc(rows, func(item any) bool {
						row := item.([]any)
						return row[0] == issueFieldHistoryKind && row[2] == issue.ID
					})
				}
				if !reflect.DeepEqual(withoutHistory(business.Content), withoutHistory(businessBefore.Content)) || !reflect.DeepEqual(business.Threads, businessBefore.Threads) {
					t.Fatal("retry changed unrelated content or thread rows")
				}
				var historyRaw []byte
				if err := source.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND id=?`, workspace, issueFieldHistoryKind, issue.ID).Scan(&historyRaw); err != nil {
					t.Fatal(err)
				}
				var history issueFieldHistory
				if err := json.Unmarshal(historyRaw, &history); err != nil || history.Version != result.Version ||
					history.Fields["title"] != result.Version || history.Fields["teamId"] != result.Version || history.Fields["stateId"] != result.Version {
					t.Fatal("retry did not commit the field-version checkpoint", history.Version, err)
				}
				matchesText := func(value any, want string) bool {
					if raw, ok := value.([]byte); ok {
						return string(raw) == want
					}
					return value == want
				}
				for name, rows := range legacyDiscussionWriteIndexes(t, source, workspace) {
					switch name {
					case "content-physical":
						continue // Checked with the field-history checkpoint above.
					case "attributes":
						// Moving to Started removes the source team's backlog recovery row.
						recovery := indexKey(triageRecoveryField(issue.Team.ID, true))
						indexesBefore[name] = slices.DeleteFunc(indexesBefore[name], func(row []any) bool {
							return matchesText(row[0], issue.ID) && matchesText(row[1], recovery)
						})
					case "issue-physical", "search":
						withoutTarget := func(rows [][]any) [][]any {
							return slices.DeleteFunc(rows, func(row []any) bool { return matchesText(row[0], issue.ID) })
						}
						rows, indexesBefore[name] = withoutTarget(rows), withoutTarget(indexesBefore[name])
					}
					if !reflect.DeepEqual(rows, indexesBefore[name]) {
						t.Fatalf("retry changed unrelated %s rows", name)
					}
				}
				events := newEvents(t, source, workspace, priorEvents)
				publicationMu.Lock()
				hooks, pushes := slices.Clone(webhooks), slices.Clone(realtime)
				publicationMu.Unlock()
				if len(events) != 1 || len(hooks) != 1 || len(pushes) != 1 {
					t.Fatal("failed attempt published or successful retry did not publish once", len(events), len(hooks), len(pushes))
				}
				if hooks[0].ID == "" || hooks[0].ID != pushes[0].ID || !hooks[0].CreatedAt.Equal(pushes[0].CreatedAt) ||
					hooks[0].CreatedAt.Before(result.UpdatedAt) || hooks[0].CreatedAt.After(finished) ||
					!slices.Equal(publicationOrder, []string{"webhook", "realtime"}) {
					t.Fatal("publication identity or clock ordering diverged")
				}
				wantPayload := domain.IssueUpdateInput{TeamID: &destination.ID, StateID: &destinationState.ID}
				var previous struct{ Title string }
				if err := json.Unmarshal(hooks[0].PreviousValues, &previous); err != nil || previous.Title != issue.Title ||
					hooks[0].Type != "issue.updated" || hooks[0].AggregateID != issue.ID ||
					!reflect.DeepEqual(discussionWriterJSON(t, hooks[0].Payload), discussionWriterJSON(t, wantPayload)) ||
					!reflect.DeepEqual(discussionWriterJSON(t, events[0]), discussionWriterJSON(t, []any{"issue.updated", issue.ID, hooks[0].Payload, hooks[0].PreviousValues})) ||
					pushes[0].Type != "issue.updated" || pushes[0].AggregateID != issue.ID {
					t.Fatal("retry published a different SQL or wire event")
				}
				if source.WorkspaceMetadataDecodes() != 0 || source.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("retry inspection retained bounded work or decoded complete metadata")
				}
			})
		})
	}
}
