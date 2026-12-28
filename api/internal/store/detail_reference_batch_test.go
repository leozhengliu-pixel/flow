package store

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Count the authorized batch reader separately from HTTP catalog readiness,
// as in TestScaleRecordPermissionDifferential.
func TestDetailReferenceBatchStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := journalScaleDatabase(t)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "workspace fixture")
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	const size = 50
	links := make([]string, size)
	for i := range links {
		links[i] = fmt.Sprintf("target-%02d", i)
	}
	if err := f.MutateWorkspace(ctx, ws, "test.detail", "", nil, func(d *domain.Bootstrap) error {
		for i, id := range links {
			d.Projects = append(d.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{team}})
			project, initiative := fmt.Sprintf("projects-%02d", i), fmt.Sprintf("initiatives-%02d", i)
			d.Projects = append(d.Projects, domain.Project{ID: project, Name: project, TeamIDs: []string{team}, DependencyIDs: slices.Clone(links)})
			d.Initiatives = append(d.Initiatives, domain.Initiative{ID: initiative, Name: initiative, Creator: d.Viewer, LeadTeamID: team, ProjectIDs: slices.Clone(links)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !f.RecordJournalReady() {
		t.Fatalf("prepare batch: %v", err)
	}
	if err := f.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	access, err := f.ResolveAccess(t.Context(), ws, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"projects", "initiatives"} {
		for _, n := range []int{5, size} {
			t.Run(fmt.Sprintf("%s/%d", kind, n), func(t *testing.T) {
				keys := make([]RecordKey, n)
				for i := range keys {
					keys[i] = RecordKey{Kind: kind, ID: fmt.Sprintf("%s-%02d", kind, n-1-i)}
				}
				count := map[string]int{}
				observed := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					switch {
					case strings.HasPrefix(q, "SELECT version,summary,omitted FROM metadata_catalog WHERE "):
						count["catalog"]++
					case strings.HasPrefix(q, "SELECT LENGTH(data),CASE WHEN LENGTH(data)<=") && strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") && len(args) == 4:
						count[fmt.Sprint(args[2])]++
					case strings.HasPrefix(q, "SELECT CASE WHEN EXISTS(SELECT 1 FROM record_journal_coverage"):
						count["coverage"]++
					case strings.Contains(q, " FROM record_versions WHERE "):
						count["versions"]++
					case strings.Contains(q, "field='projects'") && strings.Contains(q, "teamIds"):
						count["references"]++
					case strings.Contains(q, "field='initiativeRelations'"):
						count["relations"]++
					case strings.Contains(q, "field='favorites'"):
						count["favorites"]++
					}
				})
				batch, err := f.readAccessRecords(observed, access, keys, "detail")
				t.Logf("%s %s size=%d statements=%v", f.dialect, kind, n, count)
				if err != nil || len(batch.Items) != n || batch.AuthzEpoch != access.AuthzEpoch {
					t.Fatalf("batch items=%d err=%v", len(batch.Items), err)
				}
				for i, item := range batch.Items {
					var body struct {
						ID            string
						DependencyIDs []string
						ProjectIDs    []string
					}
					if item.Key != keys[i] || item.Missing || item.Omitted || item.Version == "" || json.Unmarshal(item.Data, &body) != nil || body.ID != keys[i].ID {
						t.Fatalf("incomplete detail for %v", keys[i])
					}
					got := body.DependencyIDs
					if kind == "initiatives" {
						got = body.ProjectIDs
					}
					if !slices.Equal(got, links) {
						t.Fatalf("%v returned %d links", keys[i], len(got))
					}
				}
				// Summary authorization and detail projection both read the links.
				want := map[string]int{
					"catalog": n, "coverage": n, "versions": n,
					"projects": 0, "initiatives": 0, "references": 2 * n * len(links),
					"relations": 0, "favorites": 0,
				}
				want[kind] = n
				if kind == "initiatives" {
					want["relations"], want["favorites"] = 2*n, 2*n
				}
				for group, total := range want {
					if count[group] != total {
						t.Errorf("%s statements=%d want %d", group, count[group], total)
					}
				}
			})
		}
	}
}
