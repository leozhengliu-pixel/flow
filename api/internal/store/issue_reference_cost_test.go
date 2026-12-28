package store

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Change only the reference statement at the driver boundary. Both arms run
// QueryIssueRecords, including its page packing, retries and display refresh.
func referenceSample(s *SQLiteStore, original bool, fixture string) *taskCostSample {
	return &taskCostSample{referenceSQL: func(q string) string {
		if original {
			const from = "FROM workspace_metadata_records WHERE workspace_key="
			_, rest, ok := strings.Cut(q, from)
			if !ok {
				panic("missing reference predicate")
			}
			where, _, _ := strings.Cut(rest, "\n")
			length := metadataByteLength(s.dialect, "data")
			q = fmt.Sprintf(`SELECT p.field,p.record_key,p.size_bytes,m.data FROM (
				SELECT workspace_key,field,record_key,%[1]s AS size_bytes,
				SUM(%[1]s) OVER (ORDER BY %[1]s,field,record_key ROWS UNBOUNDED PRECEDING) AS page_bytes
				%[2]s%[3]s
			) p LEFT JOIN workspace_metadata_records m ON p.page_bytes<=%[4]d
				AND m.workspace_key=p.workspace_key AND m.field=p.field AND m.record_key=p.record_key`,
				length, from, where, MetadataRecordPageMaxBytes-metadataPageOverhead)
		}
		// Inject exact bytes on read so malformed imports need no changes to
		// the database's write triggers or generated columns.
		if fixture != "" {
			table := "(SELECT workspace_key,field,record_key," + fixture + " AS data FROM workspace_metadata_records)"
			q = strings.ReplaceAll(q, "workspace_metadata_records m ON", table+" m ON")
			q = strings.ReplaceAll(q, "workspace_metadata_records WHERE", table+" src WHERE")
		}
		return q
	}}
}

func referenceStore(t *testing.T) (scaleFixture, *SQLiteStore) {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	return f, &SQLiteStore{dialect: f.dialect, db: taskCostDatabase(t, config, f.db)}
}

func TestIssueReferenceListBytes(t *testing.T) {
	compareReferenceLists(t, 1)
}

func TestIssueReferenceWindowBytes(t *testing.T) {
	f, s := referenceStore(t)
	ws := f.data.Workspace.URLKey
	for _, tc := range []struct {
		name                             string
		count, width, description, calls int
	}{
		{"long names", 50, 200 << 10, 0, 50},
		{"projected page", 2, 100 << 10, 80 << 10, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := make([]string, tc.count)
			name := strings.Repeat("n", tc.width)
			for i := range ids {
				id := fmt.Sprintf("window-%02d", i)
				ids[i] = id
				catalogScalePut(t, f.SQLiteStore, ws, "projects", id, i, domain.Project{
					ID: id, Name: name, Description: strings.Repeat("d", tc.description),
				})
			}
			c := referenceSample(s, false, "")
			ctx := context.WithValue(t.Context(), taskCostKey{}, c)
			// Inspect the rows feeding the first ordered sum, including rows
			// that the outer page cutoff never sends to the driver.
			checked := false
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if checked {
					return
				}
				_, input, ok := strings.Cut(q, " AS page_bytes")
				input, _, end := strings.Cut(input, ") p LEFT JOIN")
				if !ok || !end {
					t.Fatal("missing window input")
				}
				var rows, carried int
				count := "SELECT COUNT(*),COUNT(small) "
				dest := []any{&rows, &carried}
				if s.dialect == "postgres" {
					// Only keys and lengths enter this window.
					want := referenceSample(s, true, "").referenceSQL(q)
					if !slices.Equal(strings.Fields(q), strings.Fields(want)) {
						t.Fatalf("unexpected reference window: %s", q)
					}
					count, dest = "SELECT COUNT(*) ", []any{&rows}
				}
				if err := f.db.QueryRowContext(t.Context(), count+input, args...).Scan(dest...); err != nil {
					t.Fatal(err)
				}
				if rows != tc.count || carried != 0 {
					t.Errorf("window rows=%d non-null projections=%d", rows, carried)
				}
				checked = true
			})
			refs, err := s.readIssueReferences(ctx, ws, ids)
			if s.dialect == "postgres" {
				tc.calls = tc.count // Each original project exceeds half a page.
			}
			if err != nil || !checked || c.bodies.calls != tc.calls || c.bodies.bytes > tc.calls*(MetadataRecordPageMaxBytes-metadataPageOverhead) {
				t.Fatalf("reference SQL %+v err=%v", c.bodies, err)
			}
			for _, id := range ids {
				if refs.projects[id].Name != name {
					t.Fatalf("wrong name for %s", id)
				}
			}
		})
	}
}

func TestIssueReferenceCost(t *testing.T) {
	compareReferenceLists(t, 30)
}

func compareReferenceLists(t *testing.T, rounds int) {
	t.Helper()
	f, s := referenceStore(t)
	ws := f.data.Workspace.URLKey
	for _, tc := range []struct {
		name                            string
		projects, size, oldCalls, calls int
	}{{"wide", 100, 32 << 10, 16, 3}, {"small", 5, 2 << 10, 1, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			items := issueSearchProjectionIssues(f.data, 100)
			for i := range items {
				id := fmt.Sprintf("reference-%s-%03d", tc.name, i%tc.projects)
				items[i].Number = i + 1
				items[i].Project = &domain.ProjectSummary{ID: id}
				if i < tc.projects {
					project := domain.Project{ID: id, Name: id, Icon: "🌱", Color: "#123456"}
					raw, err := json.Marshal(project)
					if err != nil {
						t.Fatal(err)
					}
					project.Description = strings.Repeat("x", tc.size-len(raw))
					if len(catalogScalePut(t, f.SQLiteStore, ws, "projects", id, i, project)) != tc.size {
						t.Fatal("unexpected project size")
					}
				}
			}
			if err := f.ImportIssues(t.Context(), ws, items); err != nil {
				t.Fatal(err)
			}
			q := IssueRecordQuery{Workspace: ws, Limit: 100, Summary: true, TeamIDs: []string{items[0].Team.ID}}
			pool := s.db.queryPool(t.Context(), "SELECT 1")
			var samples [2][]*taskCostSample
			for round := 0; round <= rounds; round++ {
				var pages [2]IssueRecordPage
				for step := range 2 {
					arm := (round + step) % 2
					c := referenceSample(s, arm == 0, "")
					ctx := context.WithValue(t.Context(), taskCostKey{}, c)
					before := pool.Stats().WaitDuration
					start := time.Now()
					page, err := s.QueryIssueRecords(ctx, q)
					c.wall = time.Since(start)
					c.wait = pool.Stats().WaitDuration - before
					if err != nil || len(page.Items) != len(items) || c.point.calls != 1 {
						t.Fatalf("list arm=%d items=%d issue queries=%d err=%v", arm, len(page.Items), c.point.calls, err)
					}
					pages[arm] = page
					if round != 0 {
						samples[arm] = append(samples[arm], c)
					}
				}
				if !reflect.DeepEqual(pages[0], pages[1]) {
					t.Fatal("different list results")
				}
				for _, issue := range pages[1].Items {
					if issue.Project == nil || issue.Project.Name != issue.Project.ID || issue.Project.Icon != "🌱" {
						t.Fatalf("project on %s: %+v", issue.ID, issue.Project)
					}
				}
			}
			var median [2]time.Duration
			for i, name := range []string{"old", "new"} {
				v := samples[i]
				slices.SortFunc(v, func(a, b *taskCostSample) int { return cmp.Compare(a.wall, b.wall) })
				lo, hi := v[(rounds-1)/2], v[rounds/2]
				median[i] = (lo.wall + hi.wall) / 2
				t.Logf("%s n=%d p50=%s", name, rounds, median[i])
				for _, c := range []*taskCostSample{lo, hi}[:min(rounds, 2)] {
					t.Logf("%s wall=%s issue_sql=%s references=%d/%d rows/%d bytes/%s other_sql=%s pool_wait=%s remaining_server=%s",
						name, c.wall, c.point.elapsed, c.bodies.calls, c.bodies.rows, c.bodies.bytes, c.bodies.elapsed, c.other.elapsed, c.wait, c.wall-c.sql().elapsed-c.wait)
				}
			}
			old, current := samples[0][0].bodies, samples[1][0].bodies
			if old.calls != tc.oldCalls || old.bytes < tc.projects*tc.size {
				t.Errorf("original reference SQL %+v", old)
			}
			if s.dialect == "postgres" {
				if current.calls != old.calls || current.rows != old.rows || current.bytes != old.bytes {
					t.Errorf("reference SQL old=%+v new=%+v", old, current)
				}
			} else if current.calls != tc.calls || current.bytes > 256<<10 || tc.name == "small" && old.bytes != current.bytes {
				t.Errorf("reference SQL old=%+v new=%+v", old, current)
			}
			if rounds > 1 && median[1]*2 > median[0]*3 {
				t.Errorf("list p50 old=%s new=%s, want at most 1.5 times old", median[0], median[1])
			}
			if rounds > 1 && s.dialect == "mysql" && measureStoreLatency(t) {
				if tc.name == "wide" && median[1]*4 > median[0]*3 || tc.name == "small" && median[1]-median[0] > 300*time.Microsecond {
					t.Errorf("list p50 old=%s new=%s", median[0], median[1])
				}
			}
		})
	}
}

func TestIssueReferenceDifferential(t *testing.T) {
	f, s := referenceStore(t)
	ws := f.data.Workspace.URLKey
	const project, user = "key-É", "profile"
	catalogScalePut(t, f.SQLiteStore, ws, "projects", project, 0, domain.Project{ID: project})
	catalogScalePut(t, f.SQLiteStore, ws, "users", user, 0, domain.User{ID: user})
	padding := strings.Repeat("文", 2100)
	check := func(key, raw string, wantNames bool) {
		t.Helper()
		h := hex.EncodeToString([]byte(raw))
		literal := "X'" + h + "'"
		if s.dialect == "postgres" {
			literal = "decode('" + h + "','hex')"
		}
		var refs [2]issueReferences
		var names [2]IssueMilestoneNames
		var errs [2]error
		var sizes [2]int
		for i := range refs {
			c := referenceSample(s, i == 0, literal)
			ctx := context.WithValue(t.Context(), taskCostKey{}, c)
			if wantNames {
				names[i] = IssueMilestoneNames{{"inside", "next"}: ""}
				ctx = names[i].Context(ctx)
			}
			refs[i], errs[i] = s.readIssueReferences(WithDeliveryWorkspace(ctx, f.data.Workspace.ID), ws, []string{key, key, "KEY-é", key + " "})
			sizes[i] = c.bodies.bytes
			if c.bodies.calls != 1 || c.bodies.rows != 1 {
				t.Fatalf("lookup %q: %+v err=%v", key, c.bodies, errs[i])
			}
		}
		if s.dialect == "postgres" {
			if sizes[0] < len(raw) || sizes[1] != sizes[0] {
				t.Fatalf("reference bytes old=%d new=%d", sizes[0], sizes[1])
			}
		} else if key == user && strings.Contains(raw, "appScopes") && (sizes[0] < len(raw) || sizes[1] > 1024) {
			t.Fatalf("profile bytes old=%d new=%d", sizes[0], sizes[1])
		}
		if !reflect.DeepEqual(refs[0], refs[1]) || !reflect.DeepEqual(names[0], names[1]) ||
			reflect.TypeOf(errs[0]) != reflect.TypeOf(errs[1]) || fmt.Sprint(errs[0]) != fmt.Sprint(errs[1]) {
			t.Fatalf("key=%q names=%v input=%.120s old=%v new=%v", key, wantNames, raw, errs[0], errs[1])
		}
	}
	for _, fields := range []string{
		`"id":"inside","name":"🌱","icon":"a\\b","color":"red"`,
		`"ID":"inside","nAme":"a\"b","Icon":"🧑‍💻","COLOR":"blue"`,
		`"\u0069d":"inside","nam\u0065":"\ud83c\udf31","icon":"\ud800","color":"\u0000"`,
		`"id":"inside","name":"first","name":null,"NAME":"last","name":"end"`,
		`"id":"inside","name":123,"name":"text"`, `"id":"inside","name":null,"color":"null"`,
		`"id":"inside","name":"first","name":null`, `"other":{"name":"nested"}`,
		`"id":"inside","name ":"space","icon":false`, `"id":"inside","color":{}`,
		`"id":"inside","milestones":[{"id":"next","name":"🚀"},{"id":"skip","name":"x"}]`,
		`"id":"inside","milestones":42`, `"id":55`, `"name":[]`, `"id":"inside","other":1e999`,
		`"id":"inside","name":"literal \"description\":\"x\""`, `"name":01`, `"name":"\x"`,
		"\"id\":\"inside\",\"name\":\"\xff\"",
	} {
		for _, body := range []string{"", padding} {
			raw := "{" + fields + `,"description":"` + body + `"}`
			check(project, raw, false)
			if body != "" {
				check(project, raw, true)
			}
		}
	}
	for _, size := range []int{4096, 4097, 32 << 10} {
		base := `{"id":"inside","name":"test","description":""}`
		check(project, strings.Replace(base, `""`, `"`+strings.Repeat("x", size-len(base))+`"`, 1), false)
	}
	check(project, `{"id":"inside","description":"`+padding+`\"more","name":"last"}`, false)
	check(project, `{"id":"inside","description":"`+padding+`","name":"last"} trailing`, false)
	check(project, `{"id":"inside","description":"`+padding+`","name":true}`, false)
	for _, tail := range []string{`\\\"","name":"last"}`, `\x"}`, "\n\"}"} {
		check(project, `{"id":"inside","name":"first","description":"`+padding+tail, false)
	}
	for _, raw := range []string{`null`, `[]`, `"project"`, `false`, `{"id":`, `{}{}`, `{"name":"x"}` + "\x00"} {
		check(project, strings.Repeat(" ", 5000)+raw, false)
	}
	for _, fields := range []string{
		`"id":"user","name":"🪴","displayName":"x","active":true,"deleted":true,"appScopes":["read"]`,
		`"ID":"user","name":"first","NAME":null,"appTeamIds":["one"],"emailVerified":true`,
		`"id":"user","jobTitle":42`, `"outOfOfficeUntil":"invalid"`, `"name":"\u0000"`,
	} {
		check(user, "{"+fields+`,"profile":"`+padding+`"}`, false)
	}
	c := referenceSample(s, false, "")
	ctx := context.WithValue(t.Context(), taskCostKey{}, c)
	if r, err := s.readIssueReferences(WithDeliveryWorkspace(ctx, "different"), ws, []string{project, user}); err != nil || len(r.projects)+len(r.users) != 0 {
		t.Fatal("mismatched workspace", err)
	}
}
