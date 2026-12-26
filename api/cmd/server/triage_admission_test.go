package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTriageAccumulatedCandidateOrder(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	var seed domain.Bootstrap
	if err := json.Unmarshal(f.baseline, &seed); err != nil {
		t.Fatal(err)
	}
	scoped := f.triage
	scoped.Title, scoped.Description = "Marketplace image preview", "Image preview of marketplace listings."
	scoped.State.Type, scoped.TriagedAt = "backlog", nil
	ghost := scoped
	ghost.ID, ghost.Identifier, ghost.Number = "sw185-vanished", "VANISHED-900", 900
	seed.Issues = []domain.Issue{scoped}
	seed.WorkspaceSettings.FeatureSettings.TriageIntelligence.TeamAction = "hide"
	seed.WorkspaceSettings.FeatureSettings.TriageIntelligence.DuplicateAction = "auto"
	seed.WorkspaceSettings.FeatureSettings.TriageIntelligence.RelatedAction = "auto"
	seed.WorkspaceSettings.FeatureSettings.TriageIntelligence.LabelAction = "auto"
	ids := []string{scoped.ID, ghost.ID}
	sets := map[string][]domain.Issue{scoped.ID: {ghost, ghost}, ghost.ID: {scoped}}
	ctx, closeReads := beginMetadataOutputReads(context.Background())
	defer closeReads()
	source, err := f.probe.BeginIssueSuggestionCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	for _, id := range ids {
		if err := source.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
		for _, issue := range sets[id] {
			if err := source.Append(ctx, issue); err != nil {
				t.Fatal(err)
			}
		}
		if err := source.Finish(); err != nil {
			t.Fatal(err)
		}
	}
	var normalized []string
	for _, bounded := range []bool{false, true} {
		raw, err := json.Marshal(seed)
		if err != nil {
			t.Fatal(err)
		}
		var data domain.Bootstrap
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		var updated domain.Issue
		var results []domain.Issue
		generated := false
		mutate := generateTriageMutation(ctx, ids, sets, &updated, &results, &generated)
		if bounded {
			mutate = generateBoundedTriageMutation(ctx, ids, source, &updated, &results, &generated)
		}
		started := time.Now().UTC()
		if err := mutate(&data); err != nil {
			t.Fatal(err)
		}
		if !generated || len(results) != 2 || results[1].ID != ghost.ID {
			t.Fatalf("bounded=%t lost an issue supplied by an earlier candidate snapshot", bounded)
		}
		normalized = append(normalized, scaleTriageNormalize(t, []any{data, updated, results}, started))
	}
	if normalized[0] != normalized[1] {
		t.Fatal("streamed candidate encounter order changed legacy results", policyFirstDifference(normalized[0], normalized[1]))
	}
}

func TestTriageRetryResetsCandidateMutations(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	ctx, closeReads := beginMetadataOutputReads(t.Context())
	defer closeReads()
	source, err := f.probe.BeginIssueSuggestionCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	scoped := f.triage
	scoped.State.Type, scoped.TriagedAt = "backlog", nil
	candidate := scoped
	candidate.ID, candidate.Identifier, candidate.Number = "candidate", "CAND-900", 900
	if err := source.Start(ctx, scoped.ID); err != nil {
		t.Fatal(err)
	}
	if err := source.Append(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := source.Finish(); err != nil {
		t.Fatal(err)
	}
	var updated domain.Issue
	var results []domain.Issue
	var generated bool
	mutate := generateBoundedTriageMutation(ctx, []string{scoped.ID, candidate.ID}, source, &updated, &results, &generated)
	attempt := func() error {
		var data domain.Bootstrap
		if err := json.Unmarshal(f.baseline, &data); err != nil {
			t.Fatal(err)
		}
		data.Issues = []domain.Issue{scoped}
		data.WorkspaceSettings.FeatureSettings.TriageIntelligence.TeamAction = "hide"
		return mutate(&data)
	}
	before := f.probe.MetadataWorkUsedForTesting()
	if err := attempt(); err != nil || len(results) != 2 || updated.ID != candidate.ID {
		t.Fatal("expected both issues on the first attempt", err)
	}
	if edit, ok := source.Mutation(candidate.ID); !ok || edit.SuggestionsGeneratedAt == nil {
		t.Fatal("expected a scored candidate from the first group")
	}
	// On retry the first issue has left triage. Its group is never encountered.
	scoped.State.Type = "started"
	if err := attempt(); !errors.Is(err, store.ErrNoMutation) || generated || len(results) != 0 {
		t.Fatalf("retry scored an unvisited group, results=%d err=%v", len(results), err)
	}
	if _, ok := source.Mutation(candidate.ID); ok || f.probe.MetadataWorkUsedForTesting() != before {
		t.Fatal("retry retained a candidate edit or its reservations")
	}
	scoped.State.Type = "backlog"
	if err := attempt(); err != nil || len(results) != 2 || updated.ID != candidate.ID {
		t.Fatal("retry lost the original candidate group", err)
	}
}

func TestTriageScoringProjection(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	var data domain.Bootstrap
	if err := json.Unmarshal(f.baseline, &data); err != nil {
		t.Fatal(err)
	}
	settings := &data.WorkspaceSettings.FeatureSettings.TriageIntelligence
	settings.AssigneeAction, settings.ProjectAction, settings.LabelAction = "suggest", "suggest", "suggest"
	settings.DuplicateAction, settings.RelatedAction, settings.TeamAction = "suggest", "suggest", "suggest"
	target := f.triage
	target.Project, target.Assignee, target.Labels = nil, nil, nil
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	full := []triageSuggestionCandidate{
		{issue: domain.Issue{
			ID: "sw185-projection-a", Identifier: "", Title: "Title used when the identifier is empty", UpdatedAt: clock,
			Description: strings.Repeat("Unneeded after numeric scoring. ", 10000), Team: domain.Team{ID: f.private, Name: "Unneeded team name"},
			Project:  &domain.ProjectSummary{ID: "triage-p-public", Name: "Unneeded project name"},
			Assignee: &domain.User{ID: f.data.Viewer.ID, Name: "Unneeded actor name"},
			Labels:   []domain.IssueLabel{{ID: "triage-l-public", Description: "Unneeded label body"}},
		}, score: 0.8, titleScore: 0.7, descriptionScore: 0.6},
		{issue: domain.Issue{ID: "sw185-projection-b", Identifier: "PUB-999", Title: "Hidden by the identifier", UpdatedAt: clock, Team: domain.Team{ID: f.public}}, score: 0.5},
	}
	owner, err := f.probe.BeginIssueSuggestionCandidates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	scores, err := owner.BeginScores(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer scores.Close()
	projected := slices.Clone(full)
	for index := range projected {
		projected[index].issue, err = scores.Project(t.Context(), projected[index].issue)
		if err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now().UTC()
	before := generateIssueSuggestionsWithCandidates(&data, &target, clock, full)
	after := generateIssueSuggestionsWithCandidates(&data, &target, clock, projected)
	a, b := scaleTriageNormalize(t, before, started), scaleTriageNormalize(t, after, started)
	if a != b {
		t.Fatal("scoring projection changed downstream suggestions", policyFirstDifference(a, b))
	}
}

// Every issue searches up to 500 candidates in each of three legs, so a dense
// generation costs about count x min(count, 500) candidate rows per leg
// (143 s at 350 issues and 396 s at 1000 without the race
// detector). The 1000-issue batch limit runs as its own test, without the race
// detector. What the race detector checks does not grow with the batch, so its
// run keeps one dense size that still crosses the first-2000 qualification
// cutoff: 119 other scoped issues plus 119 accumulated candidates per
// encountered issue pass 2000 from the 16th issue on.
func TestTriageLargeGenerationGolden(t *testing.T) {
	size := 350
	if raceDetector {
		size = 120
	}
	largeGeneration(t, size)
}

func TestTriageThousandGenerationGolden(t *testing.T) {
	if raceDetector {
		t.Skip("the 1000-issue batch runs without the race detector (see TestTriageLargeGenerationGolden)")
	}
	largeGeneration(t, 1000)
}

func largeGeneration(t *testing.T, sizes ...int) {
	f := scaleTriageWriterSetup(t)
	workspace := f.data.Workspace.URLKey
	for _, count := range sizes {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ids := make([]string, count)
			for index := range ids {
				ids[index] = fmt.Sprintf("sw185-issue-%04d", index)
			}
			f.prepare = func(t *testing.T) {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw185_seed", "", nil, func(data *domain.Bootstrap) error {
					settings := &data.WorkspaceSettings.FeatureSettings.TriageIntelligence
					settings.AssigneeAction, settings.ProjectAction, settings.LabelAction = "suggest", "suggest", "suggest"
					settings.DuplicateAction, settings.RelatedAction, settings.TeamAction = "hide", "hide", "hide"
					data.Labels = append(data.Labels, domain.IssueLabel{ID: "sw185-label", Name: "Marketplace", Scope: "workspace"})
					for index, id := range ids {
						issue := f.triage
						issue.ID, issue.Identifier = id, fmt.Sprintf("SW185-%d", index+1)
						issue.Title, issue.Description = fmt.Sprintf("Marketplace %d", index), ""
						issue.SuggestionsGeneratedAt, issue.TriagedAt = nil, nil
						issue.State = domain.WorkflowState{ID: "triage-backlog", Name: "Triage", Type: "backlog", TeamID: f.public}
						data.Issues = append(data.Issues, issue)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			defer func() { f.prepare = nil }()
			for _, source := range []string{"warm", "reopened"} {
				t.Run(source, func(t *testing.T) {
					var head int64
					got, _ := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
						head = issueGoldenHead(t, service.store, workspace)
						r := f.literalRequest(f.data.Viewer, nil, nil)
						queries, peakWork := 0, 0
						r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) {
							queries++
							peakWork = max(peakWork, service.store.MetadataWorkUsedForTesting())
						}))
						r, closeOutput := beginRequestResourceReads(r)
						defer closeOutput()
						started := time.Now()
						results, err := service.generateTriageIntelligenceForIssues(r.Context(), workspace, ids)
						t.Logf("bounded=%t issues=%d SQL=%d SQL_sampled_peak_admitted_bytes=%d elapsed=%s", service.store.BoundedMetadataEnabled(), count, queries, peakWork, time.Since(started))
						if err != nil {
							t.Fatalf("generation bounded=%t count=%d: %v", service.store.BoundedMetadataEnabled(), count, err)
						}
						if len(results) != count {
							t.Fatalf("generated %d issues, want %d", len(results), count)
						}
						for i, issue := range results {
							if issue.ID != ids[i] || issue.SuggestionsSource != triageSourceHeuristic || issue.SuggestionsGeneratedAt == nil {
								t.Fatalf("generation result %d: id=%s source=%s", i, issue.ID, issue.SuggestionsSource)
							}
						}
						var want []triageSuggestionOutcome
						for _, id := range ids {
							want = append(want, triageSuggestionOutcome{id, "label", "active", "sw185-label"})
						}
						stored := f.storedSuggestions(t)
						var actual []triageSuggestionOutcome
						for _, item := range stored {
							if strings.HasPrefix(item.IssueID, "sw185-issue-") {
								actual = append(actual, triageSuggestionOutcome{item.IssueID, item.Type, item.State, triageSuggestionTarget(&item)})
							}
						}
						if !slices.Equal(actual, want) {
							t.Fatalf("generated %d ordered seeded labels, want %d", len(actual), count)
						}
						read, found, err := service.store.BeginInstalledMetadataRead(t.Context(), workspace)
						if err != nil || !found {
							t.Fatal("read generated suggestions", err)
						}
						defer read.Close()
						var raw strings.Builder
						if err := read.StreamFieldJSON(t.Context(), "issueSuggestions", &raw); err != nil {
							t.Fatal(err)
						}
						var installed []domain.IssueSuggestion
						if err := json.Unmarshal([]byte(raw.String()), &installed); err != nil {
							t.Fatal(err)
						}
						// PostgreSQL removes NUL from durable JSON.
						encoded, _ := json.Marshal(installed)
						persisted, _ := json.Marshal(stored)
						nul := strings.NewReplacer(`\u0000`, "")
						if nul.Replace(string(encoded)) != nul.Replace(string(persisted)) {
							t.Fatal("installed suggestions differ from stored rows")
						}
						return nil
					})
					f.checkPublication(t, head, got, "issue.suggestions_generated")
				})
			}
		})
	}
}
