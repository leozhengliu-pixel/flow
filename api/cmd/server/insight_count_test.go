package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

const insightGroups = "/api/issue-records/groups?aggregate=insightCountsV1&groupBy=none"
const insightDefault = insightGroups + "&slice=status&segment=priority"
const insightList = "/api/issue-records?projection=list&sort=createdAt&direction=asc&groupBy=none&includeTotal=false"

type insightReply struct {
	Kind, Slice, Segment, Fallback string
	Complete                       bool
	IssueCount                     int
	Rows, Segments                 []struct {
		Key   string
		Count int
	}
	Cells []struct {
		Row, Segment string
		Count        int
	}
	States []domain.WorkflowState
}

func TestInsightCountAnswers(t *testing.T) {
	p, client, user := issuePagePeer(t, func(d *domain.Bootstrap) {
		missing := d.Issues[len(d.Issues)-4]
		missing.ID, missing.Title, missing.Identifier, missing.Number, missing.State.ID = "missing-state", "Unresolved", "TEST-991", 991, "unknown-state"
		d.Issues = append(d.Issues, missing)
	})
	checkInsightDriver(t, p.config.Driver, p.repository)
	handler := holdBrowserPeer(t, p)
	get := func(path string) *httptest.ResponseRecorder { return browserPeerGET(t, p, handler, client, path) }
	got := decodeRecorder[insightReply](t, get(insightDefault+"&q=Orchard"), 200)
	if !got.Complete || got.IssueCount != 3 || len(got.States) != 1 {
		t.Fatalf("visible counts: %+v", got)
	}
	for _, suffix := range []string{"&q=Unresolved", "&releaseId=unknown"} {
		w := get(insightDefault + suffix)
		fields := decodeRecorder[map[string]any](t, w, 200)
		if len(fields) != 3 || fields["kind"] != "insightCountsV1" || fields["complete"] != false || fields["fallback"] != "pages" {
			t.Fatalf("fallback: %v", fields)
		}
	}
	for _, suffix := range []string{"&slice=priority", "&aggregate=estimatePoints", "&groupValue=a", "&cursor=x", "&limit=1", "&nested=true", "&includeStatusHistory=true", "&archived=yes", "&hideEmptySlice=1", "&filter=%7B", "&filter=" + url.QueryEscape(`{"field":"invalid"}`), "&extra=x"} {
		if w := get(insightDefault + suffix); w.Code != 400 {
			t.Errorf("%s status %d", suffix, w.Code)
		}
	}
	for _, suffix := range []string{"", "&slice=project&segment=none", "&slice=status&segment=statusType"} {
		if w := get(insightGroups + suffix); w.Code != 400 {
			t.Errorf("%s status %d", suffix, w.Code)
		}
	}
	empty := decodeRecorder[insightReply](t, get(insightDefault+"&q=AbsentTerm"), 200)
	if !empty.Complete || empty.IssueCount != 0 || empty.Cells == nil || empty.States == nil || empty.Rows == nil || empty.Segments == nil {
		t.Fatalf("empty: %+v", empty)
	}
	revokeBrowserPeerRead(t, p, client, user, "/api/issue-records/groups", insightDefault, p.peer.listIssueRecordGroups, "insightCountsV1")
}

func TestInsightCountOrdinary(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		checkInsightDriver(t, driver, repo)
		f := resourceAccessScaleFixture(t, repo)
		key, team := f.data.Workspace.URLKey, f.data.Teams[0]
		member, _ := resourceAccessScaleJoin(t, f, "Member", idgen.New("member-")+"@example.test", "member", team.ID)
		guest, _ := resourceAccessScaleJoin(t, f, "Guest", idgen.New("guest-")+"@example.test", "guest", team.ID)
		token, _ := apiKeyScopeCredential(t, f, "user", "selected", []string{team.ID}, []string{"read"})
		now := time.Now().UTC()
		item := domain.Issue{ID: "ordinary", Labels: []domain.IssueLabel{{ID: "selective", Name: "Selected"}}, Identifier: team.Key + "-991", Number: 991, Title: "Ordinary", Team: team, Creator: f.data.Viewer, State: f.data.States[0], Priority: 2, CreatedAt: now, UpdatedAt: now, Version: 1}
		if err := repo.ImportIssues(t.Context(), key, []domain.Issue{item}); err != nil {
			t.Fatal(err)
		}
		check := func(name string, w *httptest.ResponseRecorder) {
			got := decodeRecorder[insightReply](t, w, http.StatusOK)
			if !got.Complete || got.IssueCount != 1 || len(got.States) != 1 || got.States[0].ID != item.State.ID || len(got.Cells) != 1 || got.Cells[0].Segment != "2" {
				t.Fatalf("%s default chart: %+v", name, got)
			}
		}
		for name, client := range map[string]*http.Client{"admin": f.admin, "member": member, "guest": guest} {
			check(name, resourceAccessScaleRead(t, f, client, "", "GET", insightDefault, key))
		}
		check("selected team", resourceAccessScaleRead(t, f, nil, token, "GET", insightDefault, key))

		// A selective label supplies the row source. The root and 99 other
		// leaves consume the predicate budget exactly as they do on the list.
		filter := func(n int) string {
			return "&filter=" + url.QueryEscape(`{"and":[{"field":"labels","values":["selective"]}`+strings.Repeat(`,{"field":"priority","values":["2"]}`, n)+`]}`)
		}
		read := func(path string) *httptest.ResponseRecorder {
			return resourceAccessScaleRead(t, f, member, "", "GET", path, key)
		}
		page := decodeRecorder[store.IssueRecordPage](t, read(insightList+"&limit=500"+filter(99)), 200)
		if len(page.Items) != 1 || page.Items[0].ID != item.ID {
			t.Fatalf("selective list: %v", page.Items)
		}
		check("selective label", read(insightDefault+filter(99)))
		for _, path := range []string{insightList + "&limit=500", insightDefault, insightDefault + "&releaseId=unsupported"} {
			if w := read(path + filter(100)); w.Code != 400 {
				t.Errorf("over predicate budget: %s status %d", path, w.Code)
			}
		}
		fallback := decodeRecorder[insightReply](t, read(insightDefault+"&releaseId=unsupported"+filter(99)), 200)
		if fallback.Complete || fallback.Fallback != "pages" {
			t.Fatalf("release scope: %+v", fallback)
		}

		dev := &server{store: repo, authDisabled: true}
		req := httptest.NewRequestWithContext(t.Context(), "GET", insightDefault, nil)
		req.Header.Set("X-Workspace-Key", key)
		if _, q, err := dev.issueRecordsQuery(req); err != nil || q.Access != nil {
			t.Fatalf("development scope: %+v, %v", q.Access, err)
		}
		w := httptest.NewRecorder()
		dev.listIssueRecordGroups(w, req)
		check("development", w)
	}
}

func TestInsightCountWorkspaceRename(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		checkInsightDriver(t, driver, repo)
		f := resourceAccessScaleFixture(t, repo)
		key := normalizeWorkspaceKey(idgen.New("first-"))
		create := func(name string) domain.Bootstrap {
			data := authRequest[domain.Bootstrap](t, f.admin, "POST", f.host.URL+"/api/workspaces", map[string]any{"urlKey": key, "name": name, "tutorial": false}, "", 201)
			f.resources.workspaces = append(f.resources.workspaces, data.Workspace.URLKey)
			return data
		}
		index := len(f.resources.workspaces)
		original := create("Original")
		const path = insightGroups + "&slice=priority&segment=none"
		dev := &server{store: repo, authDisabled: true}
		admit := func(s *server) *http.Request {
			ctx := context.WithValue(t.Context(), authUserContextKey{}, f.data.Viewer)
			r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
			r.Header.Set("X-Workspace-Key", key)
			data, q, err := s.issueRecordsQuery(r)
			if err != nil || data.Workspace.ID != original.Workspace.ID || (q.Access == nil) != s.authDisabled {
				t.Fatalf("original scope: %v, access %+v", err, q.Access)
			}
			return r
		}
		admin, development := admit(f.service), admit(dev)
		moved := authRequest[domain.Bootstrap](t, f.admin, "PATCH", f.host.URL+"/api/workspaces/"+key, map[string]string{"urlKey": normalizeWorkspaceKey(idgen.New("next-")), "name": "Moved"}, key, 200)
		f.resources.workspaces[index] = moved.Workspace.URLKey
		check := func(s *server, r *http.Request) {
			t.Helper()
			w := httptest.NewRecorder()
			s.listIssueRecordGroups(w, r)
			if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "insightCountsV1") {
				t.Errorf("changed workspace: status %d", w.Code)
			}
		}
		check(f.service, admin)
		check(dev, development)
		next := create("Replacement")
		if next.Workspace.ID == original.Workspace.ID || next.Workspace.URLKey != key {
			t.Fatal("expected a different workspace at the original address")
		}
		now := time.Now().UTC()
		item := domain.Issue{ID: "replacement", Identifier: next.Teams[0].Key + "-1", Number: 1, Title: "Current", Team: next.Teams[0], Creator: f.data.Viewer, State: next.States[0], Priority: 2, CreatedAt: now, UpdatedAt: now, Version: 1}
		if err := repo.ImportIssues(t.Context(), key, []domain.Issue{item}); err != nil {
			t.Fatal(err)
		}
		got := decodeRecorder[insightReply](t, resourceAccessScaleRead(t, f, f.admin, "", "GET", path, key), 200)
		if !got.Complete || got.IssueCount != 1 {
			t.Fatalf("fresh read: %+v", got)
		}
		for s, r := range map[*server]*http.Request{f.service: admin, dev: development} {
			check(s, r)
			read, err := repo.BeginIssueReadSnapshot(r.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			check(s, r.WithContext(read.Context()))
			read.Close()
		}
	}
}

func checkInsightDriver(t *testing.T, driver string, repo *store.SQLiteStore) {
	t.Helper()
	if driver == "postgresql" {
		driver = "postgres"
	}
	if actual := reflect.ValueOf(repo).Elem().FieldByName("dialect").String(); actual != driver {
		t.Fatalf("opened %s, want %s", actual, driver)
	}
}

func TestInsightCountBounds(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		checkInsightDriver(t, driver, repo)
		f := resourceAccessScaleFixture(t, repo)
		key := f.data.Workspace.URLKey
		now := time.Now().UTC()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.countBounds", "", nil, func(d *domain.Bootstrap) error {
			for i := 0; i < 513; i++ {
				state := domain.WorkflowState{ID: fmt.Sprintf("column-%d", i), Name: fmt.Sprintf("State %d", i), Type: "started", Color: "#ffaabb"}
				d.States = append(d.States, state)
				title := "Included"
				if i == 512 {
					title = "Overflow"
				}
				d.Issues = append(d.Issues, domain.Issue{ID: fmt.Sprintf("bound-%d", i), Identifier: fmt.Sprintf("%s-%d", d.Teams[0].Key, 1000+i), Number: 1000 + i, Team: d.Teams[0], Creator: d.Viewer, State: state, Title: title, Priority: i % 5, CreatedAt: now, UpdatedAt: now})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		read := func(scope string) (insightReply, int64) {
			var statements atomic.Int64
			observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) })
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			})
			w := browserPeerGET(t, syncChangesPair{scalePlatformFixture: f}, observe, f.admin, scope)
			return decodeRecorder[insightReply](t, w, 200), statements.Load()
		}
		if got, _ := read(insightDefault + "&q=Included"); !got.Complete || got.IssueCount != 512 || len(got.Rows) != 512 || len(got.States) != 512 {
			t.Fatalf("512 states: %d issues, %d rows", got.IssueCount, len(got.Rows))
		}
		if got, _ := read(insightDefault); got.Complete || got.Fallback != "pages" || got.Rows != nil || got.States != nil {
			t.Fatal("expected pages beyond 512 states")
		}
		if got, _ := read(insightGroups + "&slice=priority&segment=none"); !got.Complete || got.IssueCount != 513 || len(got.States) != 0 {
			t.Fatal("priority needs no state lookup")
		}
		_, page := read(insightList + "&limit=500&q=Overflow")
		got, small := read(insightDefault + "&q=Overflow")
		if !got.Complete || got.IssueCount != 1 || small > page+2 {
			t.Fatalf("one issue: count %d, list %d statements", small, page)
		}
	}
}

func TestInsightCountDifferential(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		checkInsightDriver(t, driver, repo)
		for seed := 0; seed < 60; seed++ {
			t.Run(fmt.Sprintf("%s/seed-%d", driver, seed), func(t *testing.T) {
				rng := rand.New(rand.NewSource(int64(seed)))
				f := resourceAccessScaleFixture(t, repo)
				key, team := f.data.Workspace.URLKey, f.data.Teams[0]
				client, user := f.admin, f.data.Viewer
				var token string
				switch seed % 5 {
				case 1, 2:
					role := map[int]string{1: "member", 2: "guest"}[seed%5]
					client, user = resourceAccessScaleJoin(t, f, "Reader", idgen.New("chart-")+"@example.test", role, team.ID)
				case 3, 4:
					teams := []string{team.ID}
					if seed%5 == 4 {
						teams = []string{}
					}
					token, _ = apiKeyScopeCredential(t, f, "user", "selected", teams, []string{"read"})
					client = nil
				}
				now := time.Now().UTC()
				err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.counts", "", nil, func(d *domain.Bootstrap) error {
					teams := []domain.Team{team, {ID: "private", Key: "PRI", Private: true}, {ID: "closed", Key: "CLO"}, {ID: "archived", Key: "ARC", ArchivedAt: &now}, {ID: "child", Key: "SUB"}}
					d.Teams = append(d.Teams, teams[1:]...)
					d.TeamSettings["closed"] = domain.TeamSettings{TeamID: "closed", Access: "restricted"}
					d.TeamSettings["child"] = domain.TeamSettings{TeamID: "child", ParentTeamID: team.ID}
					d.States = append(d.States, domain.WorkflowState{ID: "copy", Name: " " + strings.ToUpper(d.States[0].Name) + " ", Type: d.States[0].Type, TeamID: "child", Color: "#ffaabb"})
					size := 25 + rng.Intn(8)
					for i := 0; i < size; i++ {
						group := teams[i%len(teams)]
						issue := domain.Issue{ID: fmt.Sprintf("chart-%d", i), Identifier: fmt.Sprintf("%s-%d", group.Key, 1000+i), Number: 1000 + i, Title: fmt.Sprintf("Chart %d", i), Creator: d.Viewer, Team: group, State: d.States[rng.Intn(len(d.States))], Priority: rng.Intn(5), CreatedAt: now, UpdatedAt: now}
						if i > 6 && rng.Intn(4) == 0 {
							issue.ArchivedAt = &now
						}
						if i == 1 {
							issue.Permissions = []domain.IssuePermission{{ID: "grant", IssueID: issue.ID, SubjectType: "user", SubjectID: user.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now}}
						}
						if i == 6 {
							parent := "chart-1"
							issue.ParentID = &parent
						}
						d.Issues = append(d.Issues, issue)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				read := func(path string) *httptest.ResponseRecorder {
					return resourceAccessScaleRead(t, f, client, token, "GET", path, key)
				}
				filter := []string{`{"and":[]}`, `{"field":"hasSubIssues","operator":"isNotEmpty"}`, `{"not":{"field":"priority","values":["0"]}}`, `{"or":[{"field":"priority","values":["1","3"]},{"field":"title","operator":"contains","values":["Chart 1"]}]}`, `{"field":"labels","operator":"in","values":["none-here"]}`, `{"field":"status","values":["started","completed"]}`}[rng.Intn(6)]
				// Give every viewer one unrestricted selection with known shares.
				if seed >= 5 && seed < 10 {
					filter = `{"and":[]}`
				}
				scope := "&q=Chart&filter=" + url.QueryEscape(filter) + "&archived=" + []string{"false", "all"}[seed%2]
				if seed%7 == 0 && seed != 7 {
					scope += "&teamId=" + url.QueryEscape(team.ID) + "&includeSubTeams=true"
				}
				var items []domain.Issue
				cursor := ""
				for {
					page := decodeRecorder[store.IssueRecordPage](t, read(insightList+scope+"&limit=4&cursor="+url.QueryEscape(cursor)), 200)
					items = append(items, page.Items...)
					if !page.HasMore {
						break
					}
					if page.NextCursor == "" || page.NextCursor == cursor || len(items) > 50 {
						t.Fatal("invalid continuation")
					}
					cursor = page.NextCursor
				}
				if seed >= 5 && seed < 10 {
					seen := map[string]bool{}
					for _, item := range items {
						seen[item.ID] = true
					}
					if seen["chart-3"] || seen["chart-2"] || seen["chart-11"] || seen["chart-1"] != (seed <= 7) || seen["chart-6"] != (seed <= 7) || seen["chart-0"] != (seed != 9) {
						t.Fatalf("unexpected viewer fixture: %v", seen)
					}
				}
				for _, slice := range []string{"status", "statusType", "priority"} {
					for _, segment := range []string{"priority", "none"} {
						hideRow, hideCol := rng.Intn(2) == 0, rng.Intn(2) == 0
						path := fmt.Sprintf("%s%s&slice=%s&segment=%s&hideEmptySlice=%t&hideEmptySegment=%t", insightGroups, scope, slice, segment, hideRow, hideCol)
						got := decodeRecorder[insightReply](t, read(path), 200)
						rows, cols, cells := map[string]int{}, map[string]int{}, map[[2]string]int{}
						states := map[string]domain.WorkflowState{}
						n := 0
						for _, item := range items {
							priority := strconv.Itoa(min(4, max(0, item.Priority)))
							if priority == "0" && (slice == "priority" && hideRow || segment == "priority" && hideCol) {
								continue
							}
							row, col := priority, "all"
							if slice != "priority" {
								row = item.State.ID
								states[row] = item.State
							}
							if segment == "priority" {
								col = priority
							}
							n++
							rows[row]++
							cols[col]++
							cells[[2]string{row, col}]++
						}
						if !got.Complete || got.Kind != "insightCountsV1" || got.Slice != slice || got.Segment != segment || got.IssueCount != n || len(got.Rows) != len(rows) || len(got.Segments) != len(cols) || len(got.Cells) != len(cells) || len(got.States) != len(states) {
							t.Fatalf("%s want %d %v got %+v", path, n, cells, got)
						}
						for _, s := range got.States {
							want := states[s.ID]
							if s.ID == "" || s.Name != want.Name || s.Type != want.Type || s.Color != want.Color {
								t.Fatalf("state %+v want %+v", s, want)
							}
							delete(states, s.ID)
						}
						for _, r := range got.Rows {
							if r.Count <= 0 || rows[r.Key] != r.Count {
								t.Fatalf("row %+v", r)
							}
							delete(rows, r.Key)
						}
						for _, c := range got.Segments {
							if c.Count <= 0 || cols[c.Key] != c.Count {
								t.Fatalf("column %+v", c)
							}
							delete(cols, c.Key)
						}
						actual := map[[2]string]int{}
						for _, c := range got.Cells {
							actual[[2]string{c.Row, c.Segment}] = c.Count
						}
						if !maps.Equal(actual, cells) {
							t.Fatalf("%s got %v want %v", path, actual, cells)
						}
					}
				}
			})
		}
	}
}

func TestInsightCountCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^TestInsightCountCost$" {
		t.Skip("explicit count measurement only")
	}
	for driver, repo := range scaleServerTestStores(t) {
		checkInsightDriver(t, driver, repo)
		rec, err := telemetry.New(telemetry.Options{Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		rec.Start()
		t.Cleanup(func() { rec.Close(context.Background()) })
		f := resourceAccessScaleFixture(t, repo)
		key, team := f.data.Workspace.URLKey, f.data.Teams[0]
		member, _ := resourceAccessScaleJoin(t, f, "Reader", idgen.New("cost-")+"@example.test", "member", team.ID)
		clients := []*http.Client{f.admin, member}
		for len(clients) < 10 {
			f.service.authLimiter = newAuthRateLimiter() // Every reader signs in from one address.
			viewer, _ := resourceAccessScaleJoin(t, f, "Reader", idgen.New("cost-")+"@example.test", "member", team.ID)
			clients = append(clients, viewer)
		}
		now := time.Now().UTC()
		for batch := 0; batch < 20; batch++ {
			items := make([]domain.Issue, 1000)
			for i := range items {
				j := batch*1000 + i
				items[i] = domain.Issue{ID: fmt.Sprintf("measure-%05d", j), Identifier: fmt.Sprintf("%s-%d", team.Key, 1000+j), Number: 1000 + j, Title: "Chart", Team: team, Creator: f.data.Viewer, State: f.data.States[(j/5)%len(f.data.States)], Priority: j % 5, CreatedAt: now, UpdatedAt: now, Version: 1}
			}
			if err := repo.ImportIssues(t.Context(), key, items); err != nil {
				t.Fatal(err)
			}
		}
		type sample struct {
			elapsed, waiting, begin time.Duration
			byGroup                 map[string]time.Duration
			statements              int64
			requests, rows, bytes   int
		}
		measure := func(t *testing.T, f scalePlatformFixture, client *http.Client, aggregate bool, scope string, want int, profile bool) sample {
			result := sample{byGroup: map[string]time.Duration{}}
			var statements atomic.Int64
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !profile {
					start := time.Now()
					f.host.Config.Handler.ServeHTTP(w, r)
					result.elapsed += time.Since(start)
					return
				}
				// As in the invitation cost fixture, sample the preceding driver
				// call at the next observer. Row iteration remains in handler time.
				ctx := rec.BeginRequest(r.Context(), r.URL.Path, r.Method)
				stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
				elapsed := func(stage telemetry.Stage) time.Duration {
					return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
				}
				var previous time.Duration
				group := "other"
				finish := func() {
					total := elapsed(telemetry.SQL)
					result.byGroup[group] += total - previous
					previous = total
				}
				ctx = store.WithSQLStatementObserver(ctx, func(stmt string) {
					statements.Add(1)
					finish()
					group = "other"
					for _, name := range []string{"issue_records", "issue_label_records", "workspace_metadata_records", "workspace_authz_epochs", "workspace_states", "workspace_memberships", "auth_sessions", "auth_users"} {
						if strings.Contains(stmt, name) {
							group = name
							break
						}
					}
				})
				start := time.Now()
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
				result.elapsed += time.Since(start)
				rec.EndRequest(ctx, w.(*httptest.ResponseRecorder).Code, false, 0)
				finish()
				result.waiting += elapsed(telemetry.MetadataReadQueue) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.WriteLockWait)
				result.begin += elapsed(telemetry.SQLBegin)
			})
			path := insightList + "&limit=500&archived=false" + scope
			if aggregate {
				path = insightDefault + "&archived=false" + scope
			}
			for {
				w := browserPeerGET(t, syncChangesPair{scalePlatformFixture: f}, handler, client, path)
				result.requests++
				result.bytes += w.Body.Len()
				if aggregate {
					got := decodeRecorder[insightReply](t, w, 200)
					if !got.Complete || got.IssueCount != want {
						t.Fatalf("unexpected count %+v", got)
					}
					result.rows = len(got.Cells)
					break
				}
				page := decodeRecorder[store.IssueRecordPage](t, w, 200)
				result.rows += len(page.Items)
				if !page.HasMore {
					break
				}
				path = insightList + "&limit=500&archived=false" + scope + "&cursor=" + url.QueryEscape(page.NextCursor)
			}
			result.statements = statements.Load()
			if !aggregate && (result.requests != (want+499)/500 || result.rows != want) {
				t.Fatalf("unexpected list %+v", result)
			}
			return result
		}
		small := resourceAccessScaleFixture(t, repo)
		smallMember, _ := resourceAccessScaleJoin(t, small, "Reader", idgen.New("cost-")+"@example.test", "member", small.data.Teams[0].ID)
		one := domain.Issue{ID: "tiny", Identifier: small.data.Teams[0].Key + "-1", Number: 1, Title: "Chart", Team: small.data.Teams[0], Creator: small.data.Viewer, State: small.data.States[0], Priority: 2, CreatedAt: now, UpdatedAt: now, Version: 1}
		if err := repo.ImportIssues(t.Context(), small.data.Workspace.URLKey, []domain.Issue{one}); err != nil {
			t.Fatal(err)
		}
		before := repo.MetadataWorkUsedForTesting()
		compare := func(f scalePlatformFixture, name, scope string, want int, viewers []*http.Client) {
			baseline := make([]sample, len(viewers))
			report := func(i int, aggregate bool, results []sample) {
				samples, observed := results[:15], results[15]
				slices.SortFunc(samples, func(a, b sample) int { return cmp.Compare(a.elapsed, b.elapsed) })
				mid := samples[7]
				if observed.statements == 0 || observed.rows != mid.rows {
					t.Fatal("missing SQL observations or changed row count")
				}
				t.Logf("%s %s viewer=%d (0=admin, others=members) aggregate=%t runs=15 p50=%s p95=%s requests=%d statements=%d responseRows=%d bytes=%d", driver, name, i, aggregate, mid.elapsed, samples[14].elapsed, mid.requests, observed.statements, mid.rows, mid.bytes)
				var sqlTime time.Duration
				for _, duration := range observed.byGroup {
					sqlTime += duration
				}
				t.Logf("profiled read total=%s driverSQL=%v begin=%s slotAndLockWait=%s remainingIncludingRowIteration=%s", observed.elapsed, observed.byGroup, observed.begin, observed.waiting, observed.elapsed-observed.begin-observed.waiting-sqlTime)
				if !aggregate {
					baseline[i] = observed
					baseline[i].elapsed = mid.elapsed
				} else if want == 1 && observed.statements > baseline[i].statements+2 {
					t.Errorf("one issue: count %d, list %d statements", observed.statements, baseline[i].statements)
				} else if name == "full" && driver != "sqlite" && 4*mid.elapsed > baseline[i].elapsed {
					t.Errorf("count p50 %s exceeds quarter of %s", mid.elapsed, baseline[i].elapsed)
				}
			}
			for _, aggregate := range []bool{false, true} {
				results := make([][16]sample, len(viewers))
				// Start all ten viewers together for each run. Profile only the last wave.
				for round := range 16 {
					var group sync.WaitGroup
					start := make(chan struct{})
					for i, client := range viewers {
						check := func() {
							if len(viewers) == 10 {
								<-start
							}
							t.Run(fmt.Sprintf("%s/count-%t/run-%d/viewer-%d", name, aggregate, round, i), func(t *testing.T) {
								results[i][round] = measure(t, f, client, aggregate, scope, want, round == 15)
							})
						}
						if len(viewers) == 10 {
							group.Go(check)
						} else {
							check()
						}
					}
					close(start)
					group.Wait()
				}
				for i := range results {
					report(i, aggregate, results[i][:])
				}
				if repo.MetadataWorkUsedForTesting() != before {
					t.Fatalf("%s work after read: %d", name, repo.MetadataWorkUsedForTesting())
				}
			}
		}
		compare(f, "full", "", 20000, clients[:2])
		compare(small, "small", "", 1, []*http.Client{small.admin, smallMember})
		compare(f, "selective", "&filter="+url.QueryEscape(`{"field":"id","values":["measure-00000"]}`), 1, clients[:2])
		compare(f, "concurrent", "", 20000, clients)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(stmt string) {
			if strings.Contains(stmt, "COUNT(*) FROM (SELECT") {
				cancel()
			}
		})
		if _, err := repo.QueryInsightCounts(store.WithDeliveryWorkspace(ctx, f.data.Workspace.ID), store.IssueRecordQuery{Workspace: key}, "status", "priority", false, false); err == nil || ctx.Err() == nil || repo.MetadataWorkUsedForTesting() != before {
			t.Fatalf("canceled read: %v, work=%d", err, repo.MetadataWorkUsedForTesting())
		}
	}
}
