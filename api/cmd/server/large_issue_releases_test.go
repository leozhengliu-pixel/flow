package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Compare both issue routes across installed and SQL-reloaded generations.
// Keep the 300,000-link row, transaction size boundaries, and peer writes
// that occur after the source was installed.
func largeIssueReleasesRun(t *testing.T, names ...string) {
	t.Helper()
	const requestWorkLimit = 256 << 20
	if slices.Contains(names, "add-to-many-issues") || slices.Contains(names, "remove-from-many-issues") {
		// Loading the 300,000-link preimage normalizes every link at once.
		// Exercise the routes with their original work limit after loading it.
		t.Setenv("FLOW_METADATA_WORK_BYTES", "1073741824")
	}
	f, seed := issueReleasesSetup(t)
	owner := f.principals[0].user
	issue := f.triage.ID
	workspace := f.data.Workspace.URLKey
	large := seed.id("large")
	readLarge := func(t *testing.T) domain.Release {
		t.Helper()
		rows := f.rows(t, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='releases' AND record_key='`+large+`'`, workspace)
		if len(rows) != 1 {
			t.Fatal("large release row missing")
		}
		var release domain.Release
		if err := json.Unmarshal([]byte(rows[0][0].(string)), &release); err != nil {
			t.Fatal(err)
		}
		return release
	}
	writeLarge := func(t *testing.T, raw []byte) {
		t.Helper()
		metadataReloadSourceExec(t, f.reader, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='releases' AND record_key=?`, raw, workspace, large)
	}
	editLarge := func(data *domain.Bootstrap, edit func(*domain.Release)) error {
		for index := range data.Releases {
			if data.Releases[index].ID == large {
				edit(&data.Releases[index])
				return nil
			}
		}
		return fmt.Errorf("large release %q missing from fixture", large)
	}
	type largeIssueReleasesCase struct {
		name                    string
		description, links, raw int
		linked, plain           bool
		peerIssue, peerName     string
		ids                     []string
		code                    int
	}
	cases := []largeIssueReleasesCase{
		{name: "add-to-many-issues", description: 64 << 10, links: 300_000, ids: []string{large}, code: http.StatusOK},
		{name: "remove-from-many-issues", description: 64 << 10, links: 300_000, linked: true, ids: []string{}, code: http.StatusOK},
		{name: "add-large-description-7mib", description: 7 << 20, links: 1000, ids: []string{large, seed.id("add")}, code: http.StatusOK},
		{name: "add-large-description-at-max", description: 10 << 20, links: 1000, ids: []string{large}, code: http.StatusOK},
		{name: "remove-large-description-at-max", description: 10 << 20, links: 1000, linked: true, ids: []string{seed.id("add")}, code: http.StatusOK},
		{name: "add-plain-description-14mb", description: 14_000_000, links: 1000, plain: true, ids: []string{large}, code: http.StatusOK},
		{name: "add-large-description-over", description: 64 << 10, links: 1000, raw: 13 << 20, ids: []string{large}},
		{name: "peer-added-issue", description: 4 << 20, links: 50_000, ids: []string{large}, code: http.StatusOK,
			peerIssue: "sw422-peer-issue"},
		{name: "peer-renamed", description: 4 << 20, links: 1000, ids: []string{large}, code: http.StatusOK,
			peerName: "Peer renamed release"},
	}
	for _, name := range names {
		index := slices.IndexFunc(cases, func(test largeIssueReleasesCase) bool { return test.name == name })
		if index < 0 {
			t.Fatal("unknown SW422 case", name)
		}
		test := cases[index]
		t.Run(name, func(t *testing.T) {
			var description string
			if test.plain {
				description = strings.Repeat("plain release notes ", test.description/20)
			} else {
				description = loopNextRunBody("legal release notes", test.description)
			}
			links := make([]string, test.links)
			for number := range links {
				links[number] = fmt.Sprintf("sw422-linked-%07d", number)
			}
			if test.linked {
				links = append(links, issue)
			}
			describe := func(release *domain.Release) {
				release.Description, release.PipelineID, release.Stage = description, seed.id("open"), "Open"
			}
			baseline := f.baseline
			defer func() {
				f.baseline, f.editBaseline, f.prepare = baseline, nil, nil
			}()
			const step = 50_000
			if test.links > step {
				// Grow the large index in batches once. Subsequent resets
				// restore only the link changed by the request.
				f.reader.query(t, `SELECT 1 FROM workspace_states WHERE workspace_key=?`, workspace).Close()
				t.Cleanup(func() {
					statement := `DELETE FROM release_issue_filter_records WHERE workspace_key=? AND release_id=?`
					if f.reader.config.Driver == "postgres" || f.reader.config.Driver == "postgresql" {
						statement = scaleDB{driver: "postgres"}.rebind(statement)
					}
					if _, err := f.reader.reader.ExecContext(context.Background(), statement, workspace, large); err != nil {
						t.Errorf("clean up large release index: %v", err)
					}
				})
				for start := 0; start < test.links; start += step {
					end := min(start+step, test.links)
					if end == test.links {
						end = len(links)
					}
					if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw422_grow", "", nil, func(data *domain.Bootstrap) error {
						return editLarge(data, func(release *domain.Release) {
							describe(release)
							release.IssueIDs = append(release.IssueIDs, links[start:end]...)
						})
					}); err != nil {
						t.Fatal(err)
					}
				}
				grown, found := f.repository.BootstrapFor(workspace)
				if !found {
					t.Fatal("large release fixture missing")
				}
				var err error
				if f.baseline, err = json.Marshal(grown); err != nil {
					t.Fatal(err)
				}
			} else {
				// Reuse the description and links in every mode and route.
				// One reset writes the preimage with the case inputs already
				// installed instead of writing the base and growing it again.
				f.editBaseline = func(data *domain.Bootstrap) {
					if err := editLarge(data, func(release *domain.Release) {
						describe(release)
						release.IssueIDs = slices.Clone(links)
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.raw > 0 {
				// The literal writer cannot seed the oversized row. Keep
				// the earlier-write fixture and reuse its exact SQL bytes.
				var raw []byte
				f.prepare = func(t *testing.T) {
					if raw == nil {
						release := readLarge(t)
						release.Description = loopNextRunBody("legal release notes", test.raw)
						var err error
						if raw, err = json.Marshal(release); err != nil {
							t.Fatal(err)
						}
					}
					writeLarge(t, raw)
					if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
				}
			}
			peerWrite := func(t *testing.T) {
				t.Helper()
				peer, err := store.OpenDatabaseContext(t.Context(), f.reader.config)
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Close()
				if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw422_peer", large, nil, func(data *domain.Bootstrap) error {
					return editLarge(data, func(release *domain.Release) {
						if test.peerIssue != "" {
							release.IssueIDs = append(release.IssueIDs, test.peerIssue)
						}
						if test.peerName != "" {
							release.Name = test.peerName
						}
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			hasPeer := test.peerIssue != "" || test.peerName != ""
			for _, alias := range []bool{true, false} {
				t.Run(fmt.Sprintf("alias=%t", alias), func(t *testing.T) {
					outcomes := f.issueReleasesDifferential(t, test.name, func(service *server) *httptest.ResponseRecorder {
						if hasPeer {
							// Commit through a second serving store after the measured source was installed.
							peerWrite(t)
						}
						service.authDisabled = !alias
						restore := service.store.SetMetadataWorkLimitForTesting(requestWorkLimit)
						defer restore()
						service.store.MetadataWorkPeakForTesting()
						w := issueReleasesRequest(t, &f, service, owner, nil, issue, test.ids, alias, false)
						peak := service.store.MetadataWorkPeakForTesting()
						if peak == 0 || peak > requestWorkLimit || service.store.MetadataWorkUsedForTesting() != 0 {
							t.Fatalf("release request used or leaked work: peak=%d live=%d", peak, service.store.MetadataWorkUsedForTesting())
						}
						t.Logf("%s alias=%t status=%d peak_work=%d", test.name, alias, w.Code, peak)
						return w
					})
					got := outcomes[0]
					if test.code != 0 && got.Code != test.code {
						t.Fatalf("status=%d want=%d body=%.300s", got.Code, test.code, got.Body)
					}
					if test.code == 0 && got.Code < http.StatusInternalServerError {
						t.Fatalf("accepted the over-limit release: status=%d body=%.300s", got.Code, got.Body)
					}
					if hasPeer {
						release := readLarge(t)
						if !slices.Contains(release.IssueIDs, issue) {
							t.Fatal("request's issue link was lost")
						}
						if test.peerIssue != "" && !slices.Contains(release.IssueIDs, test.peerIssue) {
							t.Fatal("peer's issue link was lost")
						}
						if test.peerName != "" && release.Name != test.peerName {
							t.Fatalf("release name = %q, want peer's name %q", release.Name, test.peerName)
						}
					}
				})
			}
		})
	}
}

// Separate the large indexes and description sizes so CI can shard them.
// Each fixture exercises both routes on installed and reloaded sources.
func TestLargeIssueReleasesDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "add-to-many-issues")
}

func TestLargeIssueReleasesRemoveDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "remove-from-many-issues")
}

func TestLargeIssueReleasesDescriptionDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "add-large-description-7mib")
}

func TestLargeIssueReleasesDescriptionAtMaxDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "add-large-description-at-max")
}

func TestLargeIssueReleasesRemoveDescriptionAtMaxDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "remove-large-description-at-max")
}

func TestLargeIssueReleasesPlainDescriptionDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "add-plain-description-14mb")
}

func TestLargeIssueReleasesOverLimitDescriptionDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "add-large-description-over")
}

func TestLargeIssueReleasesPeerDifferential(t *testing.T) {
	largeIssueReleasesRun(t, "peer-added-issue", "peer-renamed")
}
