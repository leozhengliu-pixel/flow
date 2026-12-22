package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type zzStep struct {
	requests, bytes int64
	cost            store.ZZCost
	wall            time.Duration
	codes           map[int]int
	digests         map[string]store.ZZCost
}

// TestZZWindowSequences sends what the web app sends when a document opens by
// direct link, up to the document itself, and counts what MySQL does for it.
func TestZZWindowSequences(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", 32))))
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	phase, lifted := os.Getenv("ZZ_PHASE"), os.Getenv("ZZ_LIFTED") != ""
	for _, size := range []string{"fits", "large"} {
		t.Run(size, func(t *testing.T) {
			repo := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "zz.fixture", "", nil, func(data *domain.Bootstrap) error {
				store.ZZFill(data, size == "large")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if lifted {
				defer repo.SetMetadataWorkLimitForTesting(32 << 30)()
				store.ZZOperationWork(32 << 30)
				defer store.ZZOperationWork(0)
			}
			peer := openScaleServerTestStore(t, config)
			edits, caughtUp := 0, 0
			current := func() bool {
				ok, err := repo.ZZCurrent(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				return ok
			}
			// Another replica commits, and this one has no word of it.
			lag := func() {
				edits++
				if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "zz.edit", "", nil, func(data *domain.Bootstrap) error {
					data.Labels[len(data.Labels)-1].Description = strings.Repeat("x", edits)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
				if current() {
					t.Fatal("the copy did not fall behind")
				}
			}
			for _, path := range []string{"installed", "SQL"} {
				if lifted && path == "SQL" {
					continue
				}
				if path == "installed" {
					if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
					if !current() {
						t.Fatal("no installed copy")
					}
				}
				steps, order := map[string]*zzStep{}, []string{}
				counting := false
				read := func(name, path2 string) []byte {
					if path == "SQL" && current() {
						if counting {
							caughtUp++
						}
						lag()
					}
					if err := repo.ZZReset(t.Context()); err != nil {
						t.Fatal(err)
					}
					start := time.Now()
					response := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, path2, workspace)
					wall := time.Since(start)
					costs, err := repo.ZZCosts(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if !counting {
						return response.Body.Bytes()
					}
					step := steps[name]
					if step == nil {
						step = &zzStep{codes: map[int]int{}, digests: map[string]store.ZZCost{}}
						steps[name], order = step, append(order, name)
					}
					step.requests, step.bytes, step.wall = step.requests+1, step.bytes+int64(response.Body.Len()), step.wall+wall
					step.codes[response.Code]++
					for text, c := range costs {
						for _, o := range []*store.ZZCost{&step.cost} {
							o.Statements, o.Examined, o.Sent, o.Micros = o.Statements+c.Statements, o.Examined+c.Examined, o.Sent+c.Sent, o.Micros+c.Micros
						}
						o := step.digests[text]
						step.digests[text] = store.ZZCost{Statements: o.Statements + c.Statements, Examined: o.Examined + c.Examined, Sent: o.Sent + c.Sent, Micros: o.Micros + c.Micros}
					}
					return response.Body.Bytes()
				}
				pages := func(name, base string) {
					for cursor, i := "", 0; i < 50; i++ {
						var page store.RecordPage
						if json.Unmarshal(read(name, base+"&cursor="+url.QueryEscape(cursor)), &page) != nil || !page.HasMore || page.Next == "" {
							return
						}
						cursor = page.Next
					}
				}
				capabilities := func(raw []byte) (string, []string) {
					var body struct {
						Head         string
						Capabilities []string
					}
					_ = json.Unmarshal(raw, &body)
					return body.Head, body.Capabilities
				}
				const reads = 10
				var answer []string
				for i := range reads + 2 {
					counting = i >= 2
					head, got := capabilities(read("1 window manifest", "/api/sync/manifest?surface=resource-window"))
					answer = got
					if slices.Contains(got, "resource-windows") {
						for _, kind := range []string{"members", "teamMembers", "invitations", "departedMembers"} {
							pages("2 "+kind, "/api/resource-windows/members?limit=50&collection="+kind)
						}
						for _, kind := range []string{"users", "initiatives", "cycles"} {
							pages("3 "+kind, "/api/sync/records?surface=resource-window&limit=100&maxBytes=262144&kind="+kind)
						}
						read("4 changes", "/api/sync/changes?surface=resource-window&after="+url.QueryEscape(head))
					} else {
						_, got = capabilities(read("2 plain manifest", "/api/sync/manifest"))
						if slices.Contains(got, "sync-v2") {
							t.Log("the plain manifest offers sync-v2")
						} else {
							read("3 bootstrap", "/api/issue-records/bootstrap")
						}
					}
				}
				var total zzStep
				line := func(name string, s *zzStep) {
					t.Logf("%s %s %s | %s: %.1f req %.1f stmt %.0f exam %.0f sent %.1f ms sql %.0f ms wall %.0f B %v", phase, size, path, name, float64(s.requests)/reads, float64(s.cost.Statements)/reads, float64(s.cost.Examined)/reads, float64(s.cost.Sent)/reads, float64(s.cost.Micros)/reads/1000, float64(s.wall.Microseconds())/reads/1000, float64(s.bytes)/reads, s.codes)
				}
				for _, name := range order {
					s := steps[name]
					line(name, s)
					total.requests, total.bytes, total.wall = total.requests+s.requests, total.bytes+s.bytes, total.wall+s.wall
					total.cost.Statements, total.cost.Examined, total.cost.Sent, total.cost.Micros = total.cost.Statements+s.cost.Statements, total.cost.Examined+s.cost.Examined, total.cost.Sent+s.cost.Sent, total.cost.Micros+s.cost.Micros
					if name[0] != '1' && name != "3 bootstrap" {
						continue
					}
					texts := []string{}
					for text := range s.digests {
						texts = append(texts, text)
					}
					slices.SortFunc(texts, func(a, b string) int { return int(s.digests[b].Micros - s.digests[a].Micros) })
					for _, text := range texts[:min(2, len(texts))] {
						c := s.digests[text]
						t.Logf("   top: %.1f stmt %.0f exam %.1f ms %.110s", float64(c.Statements)/reads, float64(c.Examined)/reads, float64(c.Micros)/reads/1000, text)
					}
				}
				line("TOTAL", &total)
				t.Logf("   manifest capabilities %v, replica caught up during a request %d times", answer, caughtUp)
			}
		})
	}
	t.Fatal("print the log")
}
