package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Keep the original scoped callback as the reference for the selection write.
func draftDiscardOriginal(s *server, w http.ResponseWriter, r *http.Request) {
	id, ctx := r.PathValue("id"), r.Context()
	if q := r.URL.Query(); q.Has("updatedAt") {
		ctx = store.WithDraftRevisions(ctx, map[string]string{id: q.Get("updatedAt")})
	}
	scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "drafts", ID: id}}}
	err := s.store.MutateWorkspaceScoped(ctx, workspaceKey(r), "draft.deleted", id, nil, scope, func(data *domain.Bootstrap) error {
		before := len(data.Drafts)
		data.Drafts = slices.DeleteFunc(data.Drafts, func(d domain.Draft) bool { return d.ID == id && d.UserID == data.Viewer.ID })
		if before == len(data.Drafts) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func draftRequest(ctx context.Context, f scalePlatformFixture, client *http.Client, method, path, body string) *http.Request {
	origin, _ := url.Parse(f.host.URL)
	return outageRequest{method, path, body, func(r *http.Request) {
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		for _, cookie := range client.Jar.Cookies(origin) {
			r.AddCookie(cookie)
		}
	}}.request(ctx)
}

// Compare the SQL rows and the three different event representations. Only
// generated IDs, clocks and absolute journal positions vary between runs.
func draftWriteEffects(t *testing.T, f scalePlatformFixture, handler http.Handler, r *http.Request, want int) any {
	t.Helper()
	ctx, repo, ws := t.Context(), f.repository, f.data.Workspace
	var live []domain.RealtimeEvent
	var hooks []domain.DomainEvent
	publisher := repo
	if read, _ := r.Context().Value(coldAuthorizationReadKey{}).(*store.ColdMetadataRead); read != nil {
		publisher = read.Store()
	}
	publisher.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if strings.HasPrefix(e.Type, "draft.") {
			live = append(live, e)
		}
	})
	publisher.SetWebhookSink(func(_ string, e domain.DomainEvent) {
		if strings.HasPrefix(e.Type, "draft.") {
			hooks = append(hooks, e)
		}
	})
	defer publisher.SetRealtimeSink(nil)
	defer publisher.SetWebhookSink(nil)
	before := journalHead(t, repo, ws.ID)
	at := time.Now().UTC()
	// The previous request can share this millisecond. Compare new entries only.
	earlier, err := repo.ListAuditEntries(ctx, ws.ID, store.AuditQuery{Since: at.Add(-time.Minute)})
	personalCheck(t, err)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s: got %d, want %d", r.Method, r.URL.Path, w.Code, want)
	}
	var rows []json.RawMessage
	personalCheck(t, repo.StreamMetadataRecords(ctx, ws.URLKey, "drafts", func(_ store.RecordKey, reader io.Reader) error {
		raw, err := io.ReadAll(reader)
		rows = append(rows, raw)
		return err
	}))
	page, err := repo.ReadCommittedChanges(ctx, ws.ID, before, 100, 0)
	personalCheck(t, err)
	if page.HasMore || page.ResyncRequired {
		t.Fatal("incomplete draft journal")
	}
	var generated string
	var stored domain.DomainEvent
	var snapshot json.RawMessage
	var actor string
	if want < 300 {
		if len(live) != 1 || len(hooks) != 1 || len(page.Transactions) != 1 {
			t.Fatalf("live=%d webhook=%d transactions=%d", len(live), len(hooks), len(page.Transactions))
		}
		id := live[0].AggregateID
		if r.Method == http.MethodPost {
			generated = id
		}
		events, err := repo.Events(ctx, id)
		personalCheck(t, err)
		i := slices.IndexFunc(events, func(e domain.DomainEvent) bool { return e.ID == live[0].ID })
		if i < 0 || hooks[0].ID != live[0].ID {
			t.Fatal("published event differs from committed event")
		}
		seq, err := repo.RecordJournalEventSeq(ctx, live[0].ID)
		personalCheck(t, err)
		epoch, err := repo.AuthzEpoch(ctx, ws.ID)
		personalCheck(t, err)
		change := &page.Transactions[0]
		if change.Seq != seq || change.AuthzEpoch != epoch {
			t.Fatal("draft event and journal do not agree on the commit")
		}
		change.Seq, change.TxID, change.AuthzEpoch = "", "", ""
		stored = events[i]
		snapshot, actor = hooks[0].Snapshot, hooks[0].ActorID
		stored.ID, live[0].ID, hooks[0].ID = "", "", ""
		live[0].Seq = 0
		found := false
		for j, record := range change.Records {
			if record.Key.Kind == "drafts" && record.Key.ID == id {
				version, deleted, err := repo.RecordVersion(ctx, ws.URLKey, record.Key)
				personalCheck(t, err)
				if version == "" || version != record.Version || deleted != record.Deleted || deleted != (r.Method == http.MethodDelete) {
					t.Fatal("draft version disagrees with journal")
				}
				found = true
			}
			change.Records[j].Version = ""
		}
		if !found {
			t.Fatal("missing draft delta")
		}
	} else if len(live)+len(hooks)+len(page.Transactions) != 0 {
		t.Fatal("refused draft wrote changes")
	}
	audit, err := repo.ListAuditEntries(ctx, ws.ID, store.AuditQuery{Since: at.Add(-time.Minute)})
	personalCheck(t, err)
	audit = slices.DeleteFunc(audit, func(entry domain.AuditLogEntry) bool {
		return slices.ContainsFunc(earlier, func(old domain.AuditLogEntry) bool { return old.ID == entry.ID })
	})
	var response json.RawMessage
	if w.Body.Len() > 0 {
		response = w.Body.Bytes()
	}
	raw, err := json.Marshal([]any{w.Code, response, rows, page.Transactions, stored, live, hooks, snapshot, actor, audit})
	personalCheck(t, err)
	return normalizeDraft(t, raw, generated, at, time.Now().UTC())
}

func draftWriteSeed(t *testing.T, f scalePlatformFixture) (string, func()) {
	repo := f.repository
	ws := f.data.Workspace
	base := idgen.New("draft_")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reset := func() {
		personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.drafts", "", nil, func(d *domain.Bootstrap) error {
			if len(d.Trash) == 0 {
				issue := domain.Issue{ID: base + "removed-issue", Team: f.data.Teams[0]}
				project := domain.Project{ID: base + "removed-project", TeamIDs: []string{issue.Team.ID}}
				if err := appendTrash(d, "issue", issue.ID, "Removed", deletedIssuePayload{Issue: issue}); err != nil {
					return err
				}
				if err := appendTrash(d, "project", project.ID, "Removed", deletedProjectPayload{Project: project}); err != nil {
					return err
				}
			}
			d.Drafts = nil
			for _, suffix := range []string{"own", "foreign", "issue", "project"} {
				item := domain.Draft{ID: base + suffix, Type: "issue", UserID: f.data.Viewer.ID, Body: "Keep", CreatedAt: at, UpdatedAt: at}
				switch suffix {
				case "foreign":
					item.UserID = base + "other"
				case "issue":
					item.Type, item.ResourceID = "comment", base+"removed-issue"
				case "project":
					item.Type, item.ResourceID = "project_update", base+"removed-project"
				}
				d.Drafts = append(d.Drafts, item)
			}
			d.Webhooks = []domain.Webhook{{ID: base + "hook", Enabled: true, URL: "https://example.test"}}
			return nil
		}))
	}

	return base, reset
}

func TestDraftDiscardDifferential(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			base, seed := draftWriteSeed(t, f)
			// Both sides run without the outer error envelope.
			original, current := draftWriteStack(t, f.service, true, nil), draftWriteStack(t, f.service, false, nil)
			for _, tc := range []struct {
				suffix string
				status int
			}{
				{"foreign", 404},
				{"own?updatedAt=2025-01-01T00:00:00Z", 409},
				{"own?updatedAt=2026-01-01T00:00:00Z", 204},
				{"issue", 204}, {"project", 204}, {"own", 404},
			} {
				run := func(h http.Handler) any {
					seed()
					if tc.status == 404 && tc.suffix == "own" {
						authRequest[json.RawMessage](t, f.admin, "DELETE", f.host.URL+"/api/drafts/"+base+"own", nil, f.data.Workspace.URLKey, 204)
					}
					r := draftRequest(t.Context(), f, f.admin, http.MethodDelete, "/api/drafts/"+base+tc.suffix, "")
					return draftWriteEffects(t, f, h, r, tc.status)
				}
				if before, after := run(original), run(current); !reflect.DeepEqual(before, after) {
					t.Errorf("discard effects changed for %s\nbefore %v\nafter  %v", tc.suffix, before, after)
				}
			}
		})
	}
}

func TestDraftDiscardSelection(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			api := f.host.URL + "/api/"
			project := authRequest[domain.Project](t, f.admin, "POST", api+"projects", map[string]any{"name": "Old name", "teamIds": []string{f.data.Teams[0].ID}, "leadId": f.data.Viewer.ID}, ws, 201)
			d := authRequest[domain.Draft](t, f.admin, "POST", api+"drafts", map[string]string{"body": "Draft"}, ws, 201)
			authRequest[domain.Project](t, f.admin, "PATCH", api+"projects/"+project.ID, map[string]string{"name": "Current project"}, ws, 200)
			authRequest[domain.User](t, f.admin, "PATCH", api+"account/profile", map[string]string{"displayName": "Current lead", "username": "current.lead"}, ws, 200)
			var largest int
			stop := repo.ObserveMetadataWorkForTesting(func(_, requested int, _ bool) { largest = max(largest, requested) })
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, draftRequest(t.Context(), f, f.admin, "DELETE", "/api/drafts/"+d.ID, ""))
			stop()
			if w.Code != 204 || !repo.BoundedMetadataEnabled() || largest >= 192<<20 {
				t.Errorf("discard HTTP %d, largest metadata reservation %d, want selection only", w.Code, largest)
			}
			for _, reload := range []bool{false, true} {
				if reload {
					personalCheck(t, repo.ReloadWorkspaceFromSQLForTesting(t.Context(), ws))
				}
				p := authRequest[domain.Project](t, f.admin, "GET", api+"projects/"+project.ID, nil, ws, 200)
				if p.Name != "Current project" || p.Lead == nil || p.Lead.DisplayName != "Current lead" {
					t.Fatal("discard changed the project or its lead display")
				}
			}
		})
	}
}
