package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestScaleProjectReads329(t *testing.T) {
	repo, actor, ctx := costScaleFixture(t)
	workspace := actor.WorkspaceKey
	const projects = 2367
	const last = "scale-project-2366"
	var body, state string
	for start := 0; start < projects; start += 600 {
		if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "test.project_reads", "", nil, func(data *domain.Bootstrap) error {
			for i := len(data.Teams); i < 411; i++ {
				id := fmt.Sprintf("team-%04d", i)
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("T%03d", i), Name: id})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id}
			}
			for i := len(data.States); i < 2455; i++ {
				id := fmt.Sprintf("state-%04d", i)
				data.States = append(data.States, domain.WorkflowState{ID: id, TeamID: data.Teams[i%411].ID, Name: id, Type: "started"})
			}
			for i := len(data.Users); i < 754; i++ {
				id := fmt.Sprintf("user-%04d", i)
				data.Users = append(data.Users, domain.User{ID: id, Name: id, Active: true})
			}
			if start == 0 {
				data.Projects = nil
			}
			for i := start; i < min(start+600, projects); i++ {
				p := domain.Project{ID: fmt.Sprintf("scale-project-%04d", i), Name: fmt.Sprintf("Project %04d", i), TeamIDs: []string{data.Teams[i%411].ID}, Status: data.ProjectStatuses[0]}
				if i < 50 {
					p.DependencyIDs = []string{last}
				}
				if p.ID == last {
					p.PreviousSlugIDs = []string{"prior-project"}
				}
				if i == 0 {
					state = p.Status.ID
					raw, err := json.Marshal(p)
					if err != nil {
						return err
					}
					body = strings.Repeat("x", 28600000/projects-len(raw))
				}
				p.Description = body
				data.Projects = append(data.Projects, p)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view}
	counts := store.CountMetadataReadsForTesting()
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"list_projects", map[string]any{"limit": float64(50)}},
		{"list_projects", map[string]any{"state": state}},
		{"get_project", map[string]any{"query": "Project 2366"}},
		{"get_project", map[string]any{"query": last}},
		{"get_project", map[string]any{"query": "/project/prior-project"}},
		{"get_project", map[string]any{"query": "absent"}},
	} {
		queries, directories := 0, 0
		observed := store.WithSQLStatementObserver(ctx, func(q string) {
			queries++
			if strings.Contains(q, "ORDER BY lower(u.display_name),u.id") {
				directories++
			}
		})
		view.MetadataWorkPeakForTesting()
		before := counts()
		result, err := s.runFlowTool(observed, actor, call.name, call.args)
		after := counts()
		t.Logf("reads=%d bytes=%d decoded=%d", after.SpoolReads-before.SpoolReads, after.SpoolBytes-before.SpoolBytes, after.DecodedBytes-before.DecodedBytes)
		peak := view.MetadataWorkPeakForTesting()
		t.Logf("%s %v SQL=%d member directories=%d peak=%d", call.name, call.args, queries, directories, peak)
		budget := int64(4 << 20)
		if call.name == "get_project" {
			budget = 256 << 10
		}
		if directories != 0 || queries > 50 || after.SpoolBytes-before.SpoolBytes > budget || view.MetadataWorkUsedForTesting() != 0 {
			t.Errorf("%s %v exceeded point/page budget", call.name, call.args)
		}
		if call.args["query"] == "absent" {
			if err == nil || !strings.HasSuffix(err.Error(), "Project 0010, Project 0011") {
				t.Errorf("missing project choices: %v", err)
			}
			continue
		}
		if err != nil {
			t.Error(err)
			continue
		}
		if call.name == "list_projects" {
			page := result.(map[string]any)
			items := page["items"].([]domain.Project)
			if len(items) != 50 || items[49].ID != "scale-project-0049" || page["nextCursor"] != "50" || items[0].Description != body || len(items[0].DependencyIDs) != 1 {
				t.Fatal("incorrect page")
			}
		} else if project := result.(domain.Project); project.ID != last || project.Description != body {
			t.Fatal("incorrect detail")
		}
	}
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "268435456")
	// Count one image build without also counting a concurrent source read.
	store.SetResidentImageWaitCapForTesting(t, time.Minute)
	view.ForgetResidentImageForTesting(workspace)
	for pass := range 2 {
		queries := 0
		observed, trace := telemetry.WithBootstrapImage(store.WithSQLStatementObserver(ctx, func(string) { queries++ }))
		r := httptest.NewRequestWithContext(observed, http.MethodGet, "/api/issue-records/bootstrap", nil)
		r.Header.Set("X-Workspace-Key", workspace)
		r, closeRead := beginRequestResourceReads(r)
		w := httptest.NewRecorder()
		before := counts()
		s.issueRecordsBootstrap(w, r)
		after := counts()
		t.Logf("reads=%d bytes=%d decoded=%d", after.SpoolReads-before.SpoolReads, after.SpoolBytes-before.SpoolBytes, after.DecodedBytes-before.DecodedBytes)
		closeRead()
		sample := trace.Sample()
		t.Logf("bootstrap pass=%d SQL=%d lookup=%s scope=%s bytes=%d peak=%d refusal=%s wait=%s build=%s",
			pass, queries, sample.Lookup, sample.BuildScope, sample.ImageBytes, view.MetadataWorkPeakForTesting(), sample.Refusal, sample.Wait, sample.Build)
		var got domain.Bootstrap
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Projects) != projects || !got.Projects[0].DescriptionOmitted || got.Projects[0].Description != "" {
			t.Fatalf("bootstrap status=%d projects=%d", w.Code, len(got.Projects))
		}
		if after.SpoolBytes-before.SpoolBytes > 20<<20 || after.DecodedBytes-before.DecodedBytes > 8<<20 || pass == 1 && after.DecodedBytes != before.DecodedBytes {
			t.Errorf("bootstrap read %d spool bytes, exceeds body-free workspace budget", after.SpoolBytes-before.SpoolBytes)
		}
		if pass == 0 && sample.BuildScope != "bootstrap_stripped" || pass == 1 && sample.Lookup != "hit" {
			t.Error("bootstrap decoded omitted bodies or failed to reuse its image")
		}
	}
}
