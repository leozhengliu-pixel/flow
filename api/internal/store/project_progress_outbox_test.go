package store

import (
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

// This test also runs against the synchronous writer. No dispatcher runs.
func TestIssueUpdateQueuesProjectProgressWithoutMetadataWrite(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	stamp := func() copyStamp {
		t.Helper()
		value, err := readMetadataStamp(t.Context(), view.db, workspace)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := stamp()
	field := scaleIssuePhysical(t, view, workspace, "projects")
	updated := scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	if updated.State.Type != "completed" || updated.Version <= issue.Version {
		t.Fatal("issue did not commit")
	}
	after := stamp()
	same := reflect.DeepEqual(field, scaleIssuePhysical(t, view, workspace, "projects"))
	var jobs int
	if err := view.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'", workspace).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if !same || after != before || jobs != 1 {
		t.Fatalf("project changed=%t metadata stamp delta=%d queued jobs=%d", !same, after.revision-before.revision, jobs)
	}
}
