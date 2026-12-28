package main

import (
	"flag"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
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

func TestInsightCountDifferential(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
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
					for i := 0; i < 25+rng.Intn(8); i++ {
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
				scope := "&q=Chart&filter=" + url.QueryEscape(filter) + "&archived=" + []string{"false", "all"}[seed%2]
				if seed%7 == 0 {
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
		f := resourceAccessScaleFixture(t, repo)
		key, team := f.data.Workspace.URLKey, f.data.Teams[0]
		member, _ := resourceAccessScaleJoin(t, f, "Reader", idgen.New("cost-")+"@example.test", "member", team.ID)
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
			elapsed               time.Duration
			statements            int64
			requests, rows, bytes int
		}
		measure := func(client *http.Client, aggregate bool, scope string) sample {
			var result sample
			var statements atomic.Int64
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) })
				start := time.Now()
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
				result.elapsed += time.Since(start)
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
					if !got.Complete || scope == "" && got.IssueCount != 20000 {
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
			if !aggregate && scope == "" && (result.requests != 40 || result.rows != 20000) {
				t.Fatalf("unexpected list %+v", result)
			}
			return result
		}
		clients := []*http.Client{f.admin, member}
		baseline := map[*http.Client]time.Duration{}
		for _, aggregate := range []bool{false, true} {
			for i, client := range clients {
				samples := make([]sample, 15)
				for j := range samples {
					samples[j] = measure(client, aggregate, "")
				}
				slices.SortFunc(samples, func(a, b sample) int { return a.elapsed.Compare(b.elapsed) })
				mid := samples[7]
				t.Logf("%s %s aggregate=%t runs=15 p50=%s p95=%s requests=%d statements=%d responseRows=%d bytes=%d", driver, []string{"admin", "member"}[i], aggregate, mid.elapsed, samples[14].elapsed, mid.requests, mid.statements, mid.rows, mid.bytes)
				if !aggregate {
					baseline[client] = mid.elapsed
					continue
				}
				if driver != "sqlite" && 4*mid.elapsed > baseline[client] {
					t.Errorf("count p50 %s exceeds quarter of %s", mid.elapsed, baseline[client])
				}
				scope := "&filter=" + url.QueryEscape(`{"field":"id","values":["measure-00000"]}`)
				page, small := measure(client, false, scope), measure(client, true, scope)
				if small.statements > page.statements+2 {
					t.Errorf("one issue: count %d, list %d statements", small.statements, page.statements)
				}
			}
		}
	}
}
