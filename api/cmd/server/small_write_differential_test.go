package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleSmallWriteGolden(t *testing.T) {
	// The previous writer's normalized outcomes are stored by section. The
	// digests keep large bodies and credential exchange responses out of the fixture.
	columns := []string{"response", "records", "events", "webhooks", "realtime", "journal", "audit"}
	raw, err := os.ReadFile("testdata/small_write_goldens.tsv")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		cells := strings.Fields(line)
		if len(cells) != len(columns)+1 || want[cells[0]] != nil {
			t.Fatalf("invalid small-write golden row %q", line)
		}
		want[cells[0]] = cells[1:]
	}
	check := func(t *testing.T, capture string) {
		seen := map[string]bool{}
		measureSmallWrites(t, capture, func(t *testing.T, route string, outcome any) {
			sections, ok := want[route]
			values := outcome.([]any)
			if !ok || seen[route] || len(values) != len(columns) {
				t.Fatalf("unexpected small-write outcome for %s", route)
			}
			seen[route] = true
			for i, value := range values {
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != sections[i] {
					t.Errorf("%s changed: got %s, want %s", columns[i], got, sections[i])
				}
			}
		})
		for route := range want {
			if !seen[route] {
				t.Errorf("golden %s was not exercised", route)
			}
		}
	}
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") == "mysql" {
		for _, capture := range []string{store.RecordJournalCaptureApplication, store.RecordJournalCaptureTriggers} {
			t.Run(capture, func(t *testing.T) { check(t, capture) })
		}
		return
	}
	check(t, "")
}

func checkRefusedLabelCascade(t *testing.T, repo *store.SQLiteStore, workspace, workspaceID, head string, keys []store.RecordKey, before any) {
	t.Helper()
	after, err := repo.RecordJournalHead(t.Context(), workspaceID)
	if err != nil || after != head {
		t.Fatalf("work refusal changed the journal head: %v", err)
	}
	if !reflect.DeepEqual(before, policyCanonicalRecords(t, repo, workspace, keys...)) {
		t.Fatal("work refusal changed the label or its reference")
	}
}

func captureSmallWriteOutcome(t *testing.T, database *scaleDatabase, handler http.Handler, request *http.Request, workspaceID, route string, status int, replacements map[string]string) any {
	t.Helper()
	repo, workspace := database.repo, database.key
	ctx := t.Context()
	before, err := repo.RecordJournalHead(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	eventBefore, err := repo.WorkspaceChangeHead(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var webhook, realtime []any
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		webhook = append(webhook, []any{event.Type, event.AggregateID, event.Payload, event.PreviousValues})
	})
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		realtime = append(realtime, []any{event.Type, event.AggregateID, event.ActorID, event.Payload})
	})
	defer repo.SetRealtimeSink(nil)
	defer repo.SetWebhookSink(nil)
	started := time.Now().UTC()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != status {
		if strings.HasPrefix(route, "oauth-") {
			t.Fatalf("status=%d, want %d", w.Code, status)
		}
		t.Fatalf("status=%d, want %d: %s", w.Code, status, w.Body.String())
	}
	response := policyDifferentialResponse(t, w, false)
	if body, ok := response.(map[string]any); ok {
		switch route {
		case "oauth-code", "oauth-refresh", "oauth-replay", "oauth-app-code", "oauth-app-supersede":
			access, _ := body["access_token"].(string)
			refresh, _ := body["refresh_token"].(string)
			if access == "" || refresh == "" {
				t.Fatal("exchange did not issue both credentials")
			}
			_, key, found, err := repo.LookupAPIKey(ctx, secretHash(access))
			if err != nil || !found {
				t.Fatal("issued access key is unavailable")
			}
			state, found, err := repo.OAuthRefreshToken(ctx, refresh)
			if err != nil || !found || !state.Active {
				t.Fatal("issued refresh key is unavailable")
			}
			if route == "oauth-code" {
				if err := repo.ReloadWorkspace(ctx, workspace); err != nil {
					t.Fatal(err)
				}
				view, finish := beginMetadataOutputReads(ctx)
				defer finish()
				data, _, err := repo.WorkspaceMetadataFieldsScoped(view, workspace, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "apiKeys", ID: key.ID}}}, "apiKeys")
				if err != nil || !slices.ContainsFunc(data.APIKeys, func(stored domain.APIKey) bool { return stored.ID == key.ID }) {
					t.Fatal("first access key disappeared after reload")
				}
			}
			if route == "oauth-replay" && replacements[refresh] != "<oauth-refresh-1>" {
				t.Fatal("replayed grant returned a different refresh token")
			}
			if strings.HasPrefix(route, "oauth-app-") && (key.Actor != "app" || body["actor"] != "app" || key.SubjectID() == key.IssuedByUserID) {
				t.Fatal("application exchange lost its actor or installer attribution")
			}
			for i, value := range []string{access, refresh, key.ID, key.Prefix, secretHash(access), state.Grant.FamilyID} {
				if value != "" && replacements[value] == "" {
					replacements[value] = "<" + route + "-" + strconv.Itoa(i) + ">"
				}
			}
		case "document-create", "document-create-linked", "document-create-template", "project-create", "project-create-dependency", "project-create-template", "document-attachment":
			for _, field := range []string{"id", "slugId", "url"} {
				if value, ok := body[field].(string); ok && value != "" {
					replacements[value] = "<" + route + "-" + field + ">"
				}
			}
			if route == "document-attachment" {
				path, _ := body["url"].(string)
				file := httptest.NewRecorder()
				handler.ServeHTTP(file, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
				raw, err := io.ReadAll(file.Result().Body)
				if err != nil || file.Code != http.StatusOK || string(raw) != "Attachment contents" {
					t.Fatalf("download status=%d, content matched=%t", file.Code, string(raw) == "Attachment contents")
				}
				if err := repo.ReloadWorkspace(ctx, workspace); err != nil {
					t.Fatal(err)
				}
				detail, err := repo.BeginDocumentRead(ctx, workspace, "", nil, store.DocumentReadRequest{Ref: "standalone-doc-0000", SkipProjects: true})
				if err != nil {
					t.Fatal(err)
				}
				defer detail.Close()
				if len(detail.Data.Documents) != 1 || len(detail.Data.Documents[0].Revisions) != 2 {
					t.Fatal("attachment write lost document history")
				}
				doc := detail.Data.Documents[0]
				if doc.Revisions[0].Content != doc.Content {
					t.Fatal("attachment write lost the current document body reference")
				}
				history := []domain.DocumentRevision{doc.Revisions[1]}
				if err := repo.LoadDocumentRevisionBodies(ctx, workspace, history); err != nil || history[0].Content != strings.Repeat(smallWritePastRevision, 128) {
					t.Fatalf("attachment write lost the offloaded revision: %v", err)
				}
			}
		case "agent-read", "agent-read-id":
			messages, _ := body["messages"].([]any)
			if len(messages) != 2 || messages[0].(map[string]any)["content"] != "Test message" ||
				messages[1].(map[string]any)["content"] != strings.Repeat(smallWriteOffloadedReply, 1024) {
				t.Fatal("mark-read response lost the conversation transcript")
			}
			if err := repo.ReloadWorkspace(ctx, workspace); err != nil {
				t.Fatal(err)
			}
		}
	}
	changes, err := repo.WorkspaceChanges(ctx, workspaceID, eventBefore, 100)
	if err != nil || changes.ResyncRequired || changes.HasMore {
		t.Fatalf("changes unavailable: %v", err)
	}
	var events []any
	for _, record := range changes.Records {
		event := record.Event
		events = append(events, []any{event.Type, event.AggregateID, event.Payload, record.ActorID})
	}
	journal, err := repo.ReadCommittedChanges(ctx, workspaceID, before, 100, 0)
	if err != nil || journal.ResyncRequired || journal.HasMore {
		t.Fatalf("journal unavailable: %v", err)
	}
	var deltas, canonical []any
	var notified bool
	for _, tx := range journal.Transactions {
		var keys []store.RecordKey
		for _, delta := range tx.Records {
			switch delta.Key.Kind {
			case "notifications":
				notified = true
			case "notificationDeliveries":
			default:
				keys = append(keys, delta.Key)
			}
			if delta.Version == "" {
				t.Fatal("journal record has no version")
			}
		}
		deltas = append(deltas, []any{tx.Records, tx.Invalidations})
		if len(keys) != 0 {
			canonical = append(canonical, policyCanonicalRecords(t, repo, workspace, keys...))
		}
	}
	if strings.HasPrefix(route, "document-trash") && !notified {
		t.Fatal("trash did not notify the subscribed workspace member")
	}
	if notified {
		rows := database.query(t, `SELECT kind,data FROM workspace_content_records WHERE workspace_key=? AND kind IN ('notification','delivery') ORDER BY kind,id`, workspace)
		defer rows.Close()
		for rows.Next() {
			var kind string
			var raw json.RawMessage
			if err := rows.Scan(&kind, &raw); err != nil {
				t.Fatal(err)
			}
			canonical = append(canonical, []any{kind, raw})
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	if status < 400 && len(events) == 0 {
		t.Fatal("successful mutation did not publish a durable event")
	}
	if status >= 400 && len(journal.Transactions)+len(events)+len(webhook)+len(realtime) != 0 {
		t.Fatal("rejected mutation left publication side effects")
	}
	audit, err := repo.ListAuditEntries(ctx, workspaceID, store.AuditQuery{Since: started})
	if err != nil {
		t.Fatal(err)
	}
	for i := range audit {
		audit[i].ID, audit[i].Hash, audit[i].Seq, audit[i].CreatedAt = "", "", 0, time.Time{}
	}
	return normalizeSmallWriteOutcome(t, []any{response, canonical, events, webhook, realtime, deltas, audit}, replacements)
}

var smallWriteGeneratedID = regexp.MustCompile(`(?:document_permission_|trash_|notification_[a-zA-Z_]*_|project_relation_)[0-9]{15,}(?:_[a-z0-9]+)?`)

func normalizeSmallWriteOutcome(t *testing.T, input any, replacements map[string]string) any {
	t.Helper()
	keys := make([]string, 0, len(replacements))
	for key := range replacements {
		if key != "" {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, key := range keys {
		pairs = append(pairs, key, replacements[key])
	}
	replace := strings.NewReplacer(pairs...)
	replaceIDs := func(value string) string {
		return smallWriteGeneratedID.ReplaceAllStringFunc(replace.Replace(value), func(id string) string {
			if value, ok := replacements[id]; ok {
				return value
			}
			name := "<generated-" + strconv.Itoa(len(replacements)) + ">"
			replacements[id] = name
			return name
		})
	}
	var normalize func(any) any
	normalize = func(value any) any {
		switch item := value.(type) {
		case map[string]any:
			result := make(map[string]any, len(item))
			keys := make([]string, 0, len(item))
			for k := range item {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				v := item[k]
				switch k {
				case "requestId":
					v = "<request>"
				case "lastReadAt", "deletedAt", "revokedAt", "expiresAt", "expires_at", "lastSeenAt", "dueAt", "nextAttemptAt":
					if v != nil {
						v = "<clock>"
					}
				case "Version", "version":
					// Keep numeric business record versions and normalize journal fingerprints.
					if _, ok := v.(string); ok {
						v = "<fingerprint>"
					}
				case "secretHash", "refreshFamilyId", "access_token", "refresh_token", "prefix":
					if v != nil && v != "" {
						v = "<credential>"
					}
				}
				result[replaceIDs(k)] = normalize(v)
			}
			return result
		case []any:
			for i, v := range item {
				item[i] = normalize(v)
			}
		case string:
			// Trash serializes the document and its link snapshot as strings.
			if strings.HasPrefix(item, "{") {
				var object map[string]any
				if json.Unmarshal([]byte(item), &object) == nil {
					return normalize(normalizePolicyJSON(t, object, false))
				}
			}
			return replaceIDs(item)
		}
		return value
	}
	return normalize(normalizePolicyJSON(t, input, false))
}
