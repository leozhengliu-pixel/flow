package store

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

// A workflow run that names an issue recounts every label's and project's
// IssueCount. Records whose stored count already equals the recount keep
// their stored frames, so the next generation's decoded images (the paged
// bootstrap's included) reuse them; a record whose count drifted is rewritten
// with the recount, and the installed values are exactly what rewriting every
// record gave. A resource-free run changes no issue and recounts nothing.
func TestWorkflowRunKeepsUnchangedCountFrames(t *testing.T) {
	f, view, workspace := coldDecodeFixture(t)
	run := func(id, resource string) {
		t.Helper()
		var closes []func()
		output := WithMetadataOutputOwner(t.Context(), func(close func()) bool {
			closes = append(closes, close)
			return true
		})
		resourceType := ""
		if resource != "" {
			resourceType = "issue"
		}
		err := view.MutateWorkflowRun(output, workspace, "ci-flow-0", resourceType, resource, nil, func(data *domain.Bootstrap) error {
			data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{ID: id, WorkflowID: "ci-flow-0", Trigger: "manual", Status: "succeeded", Attempt: 1})
			return nil
		})
		for _, close := range closes {
			close()
		}
		if err != nil && !errors.Is(err, ErrNoMutation) {
			t.Fatal(err)
		}
	}
	// rewritten lists the IDs of name's records whose frames the run did not
	// keep, after checking the field's installed value against the previous
	// one with the given records' IssueCount replaced.
	rewritten := func(before, after *metadataLogicalSource, name string, counts map[string]int) []string {
		t.Helper()
		index, _, _ := metadataLogicalField(name)
		kept := map[coldFrameKey]bool{}
		if err := before.fields[index].Children(t.Context(), func(_ reflect.Value, item metadataLogicalNode) error {
			key, ok := coldFrameKeyOf(item)
			if !ok {
				return fmt.Errorf("%s record without a frame key", name)
			}
			kept[key] = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var ids []string
		if err := after.fields[index].Children(t.Context(), func(_ reflect.Value, item metadataLogicalNode) error {
			if key, ok := coldFrameKeyOf(item); !ok || !kept[key] {
				work := &ResourceRead{store: view}
				defer work.Close()
				value, err := work.projectNode(t.Context(), item, "ID")
				if err != nil {
					return err
				}
				ids = append(ids, value.FieldByName("ID").String())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		want, err := before.fields[index].Value(t.Context(), metadataWorkBytes())
		if err != nil {
			t.Fatal(err)
		}
		got, err := after.fields[index].Value(t.Context(), metadataWorkBytes())
		if err != nil {
			t.Fatal(err)
		}
		for i := range want.Len() {
			if count, ok := counts[want.Index(i).FieldByName("ID").String()]; ok {
				want.Index(i).FieldByName("IssueCount").SetInt(int64(count))
			}
		}
		if !reflect.DeepEqual(got.Interface(), want.Interface()) {
			t.Fatalf("%s: installed records differ from the recount", name)
		}
		return ids
	}

	before := coldDecodeInstalled(t, view, workspace)
	run("count-frames-1", "count-frames-absent-issue")
	after := coldDecodeInstalled(t, view, workspace)
	for _, name := range []string{"labels", "projects"} {
		if ids := rewritten(before, after, name, nil); len(ids) != 0 {
			t.Fatalf("a run with no count change rewrote %s %v", name, ids)
		}
	}
	before.Release()

	// Drift one project's stored count: an active issue naming it appears in
	// SQL only.
	const to = "cd-project-000"
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,priority,assignee_id,project_id,creator_id,cycle_id,parent_id,sort_order,title,archived,version,created_at,updated_at,collection_order,data) VALUES(?,'count-frames-issue','CF-1','','','',0,'',?,'','','',0,'',0,0,'','',1,'{}')`, workspace, to); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, project := range []string{to} {
		var count int
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND archived=0 AND project_id=?`, workspace, project).Scan(&count); err != nil {
			t.Fatal(err)
		}
		counts[project] = count
	}
	run("count-frames-free", "")
	free := coldDecodeInstalled(t, view, workspace)
	for _, name := range []string{"labels", "projects"} {
		if ids := rewritten(after, free, name, nil); len(ids) != 0 {
			t.Fatalf("a resource-free run recounted %s %v", name, ids)
		}
	}
	free.Release()
	run("count-frames-2", "count-frames-absent-issue")
	drifted := coldDecodeInstalled(t, view, workspace)
	defer drifted.Release()
	ids := rewritten(after, drifted, "projects", counts)
	if len(ids) == 0 || len(ids) > len(counts) {
		t.Fatalf("drifted counts %v: rewrote %v", counts, ids)
	}
	for _, id := range ids {
		if _, ok := counts[id]; !ok {
			t.Fatalf("drifted counts %v: rewrote %s", counts, id)
		}
	}
	if labels := rewritten(after, drifted, "labels", nil); len(labels) != 0 {
		t.Fatalf("label counts did not change; rewrote %v", labels)
	}
	after.Release()
	t.Logf("drifted counts %v rewrote %v", counts, ids)
}
