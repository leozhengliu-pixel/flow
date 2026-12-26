package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// errorChain lists every error in the tree with its Go type.
func errorChain(err error) string {
	if err == nil {
		return "nil"
	}
	line := fmt.Sprintf("%T %q", err, err)
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		var parts []string
		for _, cause := range wrapped.Unwrap() {
			parts = append(parts, errorChain(cause))
		}
		return line + " <- [" + strings.Join(parts, "; ") + "]"
	case interface{ Unwrap() error }:
		if cause := wrapped.Unwrap(); cause != nil {
			return line + " <- " + errorChain(cause)
		}
	}
	return line
}

// recentVisit sends one visit through the session checks of the server and the
// route's own steps, and keeps the error that the route would only log.
type recentVisit struct {
	service *server
	saves   documentSaves
	sign    func(*http.Request)
	// admitted runs after the server found its copy current and before the
	// route reads the workspace.
	admitted func()
}

// rows reports that the visit was decided from the stored rows, because the
// server's copy was behind them.
func (v recentVisit) post(ctx context.Context, id string) (w *httptest.ResponseRecorder, chain string, rows bool) {
	var mu sync.Mutex
	var statements []string
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		mu.Lock()
		defer mu.Unlock()
		line := strings.Join(strings.Fields(query), " ")
		statements = append(statements, line[:min(len(line), 160)])
		rows = rows || strings.Contains(query, "FROM workspace_metadata_records p")
	})
	body, _ := json.Marshal(map[string]string{"type": "document", "id": id})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, v.saves.host.URL+"/api/recent", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", v.saves.workspace)
	r.Header.Set("Origin", v.saves.host.URL)
	v.sign(r)
	w = httptest.NewRecorder()
	v.service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !v.service.pointRoute(r) || !recentPointRequest(r) {
			chain = "the visit left the point route"
		}
		if v.admitted != nil {
			v.admitted()
		}
		workspace, visible, err := v.service.authorizeRecentResource(r, "document", id)
		if err != nil {
			mu.Lock()
			last := statements[max(0, len(statements)-4):]
			chain = "authorization: " + errorChain(err) + "\n  after " + strings.Join(last, "\n  after ")
			mu.Unlock()
			issueRecordsErrorFor(w, r, err)
			return
		}
		if !visible {
			chain = "not visible"
			writeError(w, http.StatusForbidden, "Resource is outside your workspace")
			return
		}
		err = v.service.store.RecordRecent(r.Context(), workspace, authUser(r).ID, "document", id)
		if err != nil {
			chain = "upsert: " + errorChain(err)
		}
		respondMutation(w, err, http.StatusNoContent, nil)
	})).ServeHTTP(w, r)
	return w, chain, rows
}

func TestRecentArchivedDocumentUsesDocumentAccess(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, _ := f.join(t, "Project member", "member", f.public)
	project := f.project(t, "Shared project", f.public)
	id := f.document(t, map[string]any{"teamIds": []string{f.private}, "projectIds": []string{project}})
	visit := map[string]string{"type": "document", "id": id}
	f.patch(t, "/api/documents/"+id, map[string]any{"archived": true})
	if doc := f.storedDocument(t, id); doc.ArchivedAt == nil || doc.Restricted {
		t.Fatal("expected an archived, unrestricted document")
	}

	authRequest[any](t, member, http.MethodGet, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusNotFound)
	recent := f.host.URL + "/api/recent"
	authRequest[any](t, member, http.MethodPost, recent, map[string]string{"type": "project", "id": project}, f.key, http.StatusNoContent)
	authRequest[any](t, member, http.MethodPost, recent, visit, f.key, http.StatusForbidden)
	authRequest[any](t, f.admin, http.MethodPost, recent, visit, f.key, http.StatusNoContent)
}

// A save commits a document's row after a visit was admitted, and the server's
// own copy does not have it yet. The visit is decided from that row, whose
// newest version refers to the document's own text.
func TestRecentDocumentVisitBeforeTheSaveIsInstalled(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	f.service.documentTeamRestrictions = true
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	d := newDocumentSaves(t, f.admin, f.host, workspace, team)
	sign, _ := d.session(f.admin)
	other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams", map[string]string{"name": "Other", "key": "OTH"}, "", http.StatusCreated)
	guest, _ := resourceAccessScaleJoin(t, f, "Guest", idgen.New("scale-p03-guest-")+"@example.test", "guest", other.ID)
	signGuest, _ := d.session(guest)
	member, _ := resourceAccessScaleJoin(t, f, "Member", idgen.New("scale-p03-member-")+"@example.test", "member", team)
	signMember, _ := d.session(member)
	id := strings.TrimPrefix(d.path, "/api/documents/")
	if w := d.save(t.Context(), sign, `{"content":"Text of the document"}`); w.Code != http.StatusOK {
		t.Fatalf("save the text: %d %s", w.Code, w.Body)
	}

	for _, test := range []struct {
		name     string
		sign     func(*http.Request)
		want     int
		restrict bool
		fields   string
	}{
		{name: "owner", sign: sign, want: http.StatusNoContent},
		{name: "member of the team", sign: signMember, want: http.StatusNoContent},
		{name: "guest of another team", sign: signGuest, want: http.StatusForbidden},
		{name: "member after a restriction", sign: signMember, want: http.StatusForbidden, restrict: true},
		{name: "owner after a restriction", sign: sign, want: http.StatusNoContent},
		{name: "owner while it is archived", sign: sign, want: http.StatusForbidden, fields: `,"archived":true`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.restrict {
				authRequest[map[string]any](t, f.admin, http.MethodPatch, f.host.URL+d.path+"/access", map[string]string{"level": "restricted"}, workspace, http.StatusOK)
			}
			title := "Title for the " + test.name
			var row []byte
			committed, release := make(chan struct{}), make(chan struct{})
			f.repository.PauseAfterCommitForTesting(t, func(tx *sql.Tx) (bool, error) {
				err := tx.QueryRow("SELECT data FROM workspace_metadata_records WHERE field='documents' AND record_key='" + id + "'").Scan(&row)
				return bytes.Contains(row, []byte(title)), err
			}, func() {
				close(committed)
				<-release
			})
			var save sync.WaitGroup
			visit := recentVisit{service: f.service, saves: d, sign: test.sign, admitted: func() {
				save.Go(func() {
					if w := d.save(t.Context(), sign, fmt.Sprintf(`{"title":%q%s}`, title, test.fields)); w.Code != http.StatusOK {
						t.Errorf("save the title: %d %s", w.Code, w.Body)
					}
				})
				select {
				case <-committed:
				case <-time.After(20 * time.Second):
					t.Error("the title was not committed")
				}
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			w, chain, rows := visit.post(ctx, id)
			close(release)
			save.Wait()
			if w.Code != test.want || !rows {
				t.Errorf("visit answered %d, want %d, decided from rows %t: %s\n  %s", w.Code, test.want, rows, strings.TrimSpace(w.Body.String()), chain)
			}
			if !bytes.Contains(bytes.ReplaceAll(row, []byte(" "), nil), []byte(`"_offloaded":{"body":"document"}`)) {
				t.Error("the row's newest version does not refer to the document's text")
			}
		})
	}
}

// Two tabs of one person open a document while it is saved. A visit is stored,
// or refused as busy with a delay, and never fails.
func TestRecentDocumentVisitsDuringSaves(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	config.MaxOpenConns = 16
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	d := newDocumentSaves(t, f.admin, f.host, workspace, team)
	sign, _ := d.session(f.admin)
	visit := recentVisit{service: f.service, saves: d, sign: sign}
	id := strings.TrimPrefix(d.path, "/api/documents/")

	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	var visits, busy, stored, fromRows, failures atomic.Int64
	var tabs, writers sync.WaitGroup
	done := make(chan struct{})
	write := func(name string, send func(n int) *httptest.ResponseRecorder) {
		writers.Go(func() {
			codes := map[int]int{}
			for n := 0; ; n++ {
				select {
				case <-done:
					t.Logf("%s answers %v", name, codes)
					return
				default:
				}
				codes[send(n).Code]++
			}
		})
	}
	// The writers outlive the visits' deadline, so that no save is cut off.
	write("title", func(n int) *httptest.ResponseRecorder {
		return d.save(t.Context(), sign, fmt.Sprintf(`{"title":"Title %d"}`, n))
	})
	write("text", func(n int) *httptest.ResponseRecorder {
		return d.save(t.Context(), sign, fmt.Sprintf(`{"content":%q}`, strings.Repeat(fmt.Sprintf("Text %d. ", n), 1+n%200)))
	})
	write("another document", func(n int) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, d.host.URL+"/api/documents", strings.NewReader(fmt.Sprintf(`{"title":"Other %d","teamIds":[%q]}`, n, team)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", workspace)
		r.Header.Set("Origin", d.host.URL)
		sign(r)
		w := httptest.NewRecorder()
		d.host.Config.Handler.ServeHTTP(w, r)
		time.Sleep(20 * time.Millisecond)
		return w
	})
	for range 2 {
		tabs.Go(func() {
			for ctx.Err() == nil && failures.Load() < 5 && visits.Add(1) <= 3000 {
				w, chain, rows := visit.post(ctx, id)
				if rows {
					fromRows.Add(1)
				}
				switch {
				case ctx.Err() != nil:
				case w.Code == http.StatusNoContent && chain == "":
					stored.Add(1)
				case w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "":
					busy.Add(1)
				default:
					failures.Add(1)
					t.Errorf("visit answered %d %s\n  %s", w.Code, strings.TrimSpace(w.Body.String()), chain)
				}
			}
		})
	}
	tabs.Wait()
	close(done)
	writers.Wait()
	t.Logf("visits stored %d, decided from rows %d, refused as busy %d, failed %d", stored.Load(), fromRows.Load(), busy.Load(), failures.Load())
	if stored.Load() == 0 {
		t.Error("no visit was stored")
	}
	recent := authRequest[domain.Document](t, f.admin, http.MethodGet, d.host.URL+d.path, nil, workspace, http.StatusOK)
	if recent.ID != id {
		t.Errorf("document %q after the saves", recent.ID)
	}
}
