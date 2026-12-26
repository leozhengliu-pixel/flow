package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

// The fixture has three projects per label and an initiative using label 1.
// Apply the same reference cleanup as the route to each projected row.
func removeColdFixtureLabel(id string) func(*domain.Bootstrap) error {
	remove := removeTestLabel(id)
	return func(data *domain.Bootstrap) error {
		if err := remove(data); err != nil {
			return err
		}
		for i := range data.Initiatives {
			ids := data.Initiatives[i].LabelIDs
			data.Initiatives[i].LabelIDs = slices.DeleteFunc(ids, func(v string) bool { return v == id })
		}
		return nil
	}
}

// The directory delete and tombstone are staged before the project scan.
// Accepting an unchanged project would commit a dangling reference. Reject
// the callback and roll back the entire attempt before publishing anything.
func TestLabelHotDeletionRejectsDanglingReference(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	ctx := t.Context()
	const id = "ci-label-1"
	head := scaleHead(t, f)
	var projects, events, hooks int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	view.SetWebhookSink(func(_ string, _ domain.DomainEvent) { hooks++ })
	err := view.MutateLabelDeletion(ctx, workspace, "label.deleted", id, false, func(data *domain.Bootstrap) error {
		// An initiative may sort before the first project. Isolate the
		// invalid project callback even when both kinds are affected.
		if len(data.Initiatives) > 0 {
			return removeColdFixtureLabel(id)(data)
		}
		for _, project := range data.Projects {
			if slices.Contains(project.LabelIDs, id) {
				projects++
			}
		}
		return nil
	})
	if !errors.Is(err, ErrMetadataRecordQuery) || projects != 1 {
		t.Fatalf("project callbacks=%d deletion=%v", projects, err)
	}
	var labels, tombstones, jobs, persisted int
	if err := f.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?),
		(SELECT COUNT(*) FROM issue_label_tombstones WHERE workspace_key=? AND label_id=?),
		(SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?),
		(SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='label.deleted' AND aggregate_id=?)`,
		workspace, id, workspace, id, workspace, PostCommitCascadeIssueLabels, f.data.Workspace.ID, id).Scan(&labels, &tombstones, &jobs, &persisted); err != nil {
		t.Fatal(err)
	}
	if labels != 1 || tombstones != 0 || jobs != 0 || persisted != 0 || events != 0 || hooks != 0 || scaleHead(t, f) != head {
		t.Fatalf("labels=%d tombstones=%d jobs=%d persisted=%d events=%d hooks=%d", labels, tombstones, jobs, persisted, events, hooks)
	}
	coldIncrementalAssertExact(t, f, view, workspace, "rejected label deletion")
	if err := view.MutateLabelDeletion(ctx, workspace, "label.deleted", id, false, removeColdFixtureLabel(id)); err != nil {
		t.Fatal(err)
	}
	got := coldIncrementalAssertExact(t, f, view, workspace, "completed label deletion")
	for _, p := range got.Projects {
		if slices.Contains(p.LabelIDs, id) {
			t.Fatalf("project %s retained deleted label", p.ID)
		}
	}
	for _, initiative := range got.Initiatives {
		if slices.Contains(initiative.LabelIDs, id) {
			t.Fatalf("initiative %s retained deleted label", initiative.ID)
		}
	}
	if events != 1 || hooks != 1 {
		t.Fatalf("events=%d hooks=%d", events, hooks)
	}
}

// The viewer is a logical default. Persisting it would turn a later viewer
// change into an explicit creator, while copying the raw row into memory
// would erase it. Unknown members belong to the original SQL representation.
func TestLabelHotDeletionPreservesDefaults(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	ctx := t.Context()
	const id = "ci-label-1"
	const initiative = "ci-initiative-0"
	const project = "ci-project-01"
	read := func(field, key string) []byte {
		t.Helper()
		var raw []byte
		if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", workspace, field, key).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := map[string][]byte{}
	for field, key := range map[string]string{"initiatives": initiative, "projects": project} {
		raw := read(field, key)
		if field == "projects" {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			fields["scopeHistory"] = json.RawMessage(`[]`)
			fields["completedScopeHistory"] = json.RawMessage(`null`)
			fields["comments"] = json.RawMessage(`[{"id":"first","body":"original"}]`)
			var err error
			raw, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
		}
		withExtra := bytes.Replace(raw, []byte("{"), []byte(`{"opaque":{"labelIds":["ci-label-1"],"keep":-0},`), 1)
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?", withExtra, workspace, field, key); err != nil {
			t.Fatal(err)
		}
		before[field] = withExtra
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	remove := removeColdFixtureLabel(id)
	visited := false
	err := view.MutateLabelDeletion(ctx, workspace, "label.deleted", id, false, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			p := &data.Projects[i]
			if p.ID == project {
				if p.ScopeHistory == nil || len(p.ScopeHistory) != 0 || p.CompletedScopeHistory != nil ||
					len(p.Comments) != 1 || p.Comments[0].Body != "original" {
					t.Fatal("project callback lost the original histories or comment")
				}
				visited = true
				p.Name = "ignored"
				p.Comments[0].Body = "ignored"
			}
		}
		return remove(data)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !visited {
		t.Fatal("project callback did not run")
	}
	got := coldIncrementalAssertExact(t, f, view, workspace, "label defaults")
	for field, key := range map[string]string{"initiatives": initiative, "projects": project} {
		old := before[field]
		literal := []byte(`"labelIds":["ci-label-1"]`)
		at := bytes.LastIndex(old, literal)
		if at <= bytes.Index(old, literal) {
			t.Fatalf("%s reference fixture", field)
		}
		want := append(bytes.Clone(old[:at]), []byte(`"labelIds":[]`)...)
		want = append(want, old[at+len(literal):]...)
		if !bytes.Equal(read(field, key), want) {
			t.Fatalf("rewrote unrelated %s fields", field)
		}
	}
	var raw domain.Initiative
	if err := json.Unmarshal(read("initiatives", initiative), &raw); err != nil || raw.Creator.ID != "" {
		t.Fatalf("persisted a default creator: %v", err)
	}
	index := slices.IndexFunc(got.Initiatives, func(item domain.Initiative) bool { return item.ID == initiative })
	if index < 0 || got.Viewer.ID == "" || got.Initiatives[index].Creator.ID != got.Viewer.ID {
		t.Fatal("lost default creator")
	}
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	i, _, _ := metadataLogicalField("initiatives")
	defaults := source.fields[i].initiativeCreatorDefaults()
	if defaults == nil || !slices.Contains(defaults.ordinals[:defaults.count], index) {
		t.Fatal("lost default creator provenance")
	}
}
