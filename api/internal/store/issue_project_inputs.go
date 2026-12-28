package store

import (
	"context"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// Project inputs extend the frozen non-project selector with project
// references, legacy editor snapshots (DescriptionState: its mention checks
// read the owned issueEditorLookups) and actual team moves (the label and
// SLA closure of loadIssueSelectedInputs plus the attached documents).
// CRDT snapshots use the write-owned metered editor validator.
func issueProjectInputsSupported(_ domain.Issue, _ domain.IssueUpdateInput) bool {
	return true
}

func (s *SQLiteStore) loadIssueProjectInputs(ctx context.Context, workspace string, data *domain.Bootstrap, target domain.Issue, input domain.IssueUpdateInput) (_ *issueHotInputs, err error) {
	return s.loadIssueProjectInputsFrom(ctx, workspace, data, target, input, nil, nil)
}

func (s *SQLiteStore) loadIssueProjectInputsFrom(ctx context.Context, workspace string, data *domain.Bootstrap, target domain.Issue, input domain.IssueUpdateInput, source *metadataLogicalSource, points *documentPointIndex) (_ *issueHotInputs, err error) {
	if !issueProjectInputsSupported(target, input) {
		return nil, ErrBoundedMetadataCoverage
	}
	read, err := s.loadIssueSelectedInputsFrom(ctx, workspace, data, target, input, source)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			read.close()
		}
	}()
	projects, err := read.keys(ctx)
	if err != nil {
		return nil, err
	}
	for _, issue := range data.Issues {
		if issue.Project != nil {
			if err := read.addKey(ctx, projects, issue.Project.ID); err != nil {
				return nil, err
			}
		}
	}
	if input.ProjectID != nil {
		if err := read.addKey(ctx, projects, *input.ProjectID); err != nil {
			return nil, err
		}
	}
	if err := read.selectSliceByID(ctx, "projects", projects, issueProjectFields...); err != nil {
		return nil, err
	}
	if read.move != nil {
		// moveIssueDocuments re-derives the scope of the documents attached
		// to the moved issue (with the projects they name).
		if err := read.loadMoveDocuments(ctx, map[string]bool{target.ID: true}, points); err != nil {
			return nil, err
		}
	}
	return read, ctx.Err()
}

func (s *metadataLogicalSource) prepareMoveDocuments(ctx context.Context, team *string) *documentPointIndex {
	if s == nil || team == nil {
		return nil
	}
	index, _, _ := metadataLogicalField("documents")
	points := s.fields[index].documentPointIndex()
	if points != nil {
		s.prepareIssueRows(ctx, "documents")
	}
	return points
}

func (r *issueHotInputs) loadMoveDocuments(ctx context.Context, issues map[string]bool, points *documentPointIndex) error {
	index, _, _ := metadataLogicalField("documents")
	frame := r.source.fields[index]
	if points == nil || points.frame != frame {
		return r.loadIssueDocuments(ctx, issues)
	}
	attached, ok := frame.issueRows(ctx, r, issues)
	if !ok {
		return r.loadIssueDocuments(ctx, issues)
	}
	seen := map[string]bool{}
	count := 0
	for _, row := range attached {
		id := points.rows[row.position].id
		if seen[id] {
			continue
		}
		if err := r.reserve(ctx, uint64(len(id))*8+1024); err != nil {
			return err
		}
		seen[id] = true
		count += len(points.byID[id])
	}
	if count > 0 {
		if err := r.reserve(ctx, uint64(count)*uint64(reflect.TypeFor[metadataLogicalIndexed]().Size())); err != nil {
			return err
		}
	}
	selected := make([]metadataLogicalIndexed, 0, count)
	for id := range seen {
		for _, position := range points.byID[id] {
			selected = append(selected, metadataLogicalIndexed{position, points.rows[position].node})
		}
	}
	slices.SortFunc(selected, func(a, b metadataLogicalIndexed) int { return a.position - b.position })
	if err := r.appendSelected(ctx, index, selected); err != nil {
		return err
	}
	return r.loadDocumentProjects(ctx)
}

// Attached document scope is selected separately from project editing. The
// native record remains the mutation preimage, including its time values.
func (r *issueHotInputs) loadIssueDocuments(ctx context.Context, issueIDs map[string]bool) error {
	documents, err := r.keys(ctx)
	if err != nil {
		return err
	}
	index, _, _ := metadataLogicalField("documents")
	if err := r.source.fields[index].Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		wanted, err := issueHotMatches(ctx, record, "IssueID", issueIDs)
		if err != nil || !wanted {
			return err
		}
		_, err = r.withHeader(ctx, record, []string{"ID"}, func(value reflect.Value) (bool, error) {
			id := value.Interface().(domain.Document).ID
			if !documents[id] {
				if uint64(len(id)) > (uint64(metadataWorkBytes())-512)/8 {
					return false, ErrMetadataWorkBudget
				}
				if err := r.reserve(ctx, uint64(len(id))*8+512); err != nil {
					return false, err
				}
				if err := r.addKey(ctx, documents, id); err != nil {
					return false, err
				}
			}
			return true, nil
		})
		return err
	}); err != nil {
		return err
	}
	// An unattached duplicate of an attached document still participates in
	// documentScopes' last-ID precedence and the canonical record delta.
	if err := r.selectSlice(ctx, "documents", func(record metadataLogicalNode) (bool, error) {
		return issueHotMatches(ctx, record, "ID", documents)
	}); err != nil {
		return err
	}
	return r.loadDocumentProjects(ctx)
}

func (r *issueHotInputs) loadDocumentProjects(ctx context.Context) error {
	projects, err := r.keys(ctx)
	if err != nil {
		return err
	}
	for _, document := range r.data.Documents {
		for _, id := range document.ProjectIDs {
			if err := r.addKey(ctx, projects, id); err != nil {
				return err
			}
		}
	}
	for _, project := range r.data.Projects {
		delete(projects, project.ID)
	}
	return r.selectSliceByID(ctx, "projects", projects, issueProjectFields...)
}

func (r *issueHotInputs) installProjects(data, baseline *domain.Bootstrap) {
	r.install(data, baseline)
	for _, name := range []string{"projects", "documents"} {
		index, _, _ := metadataLogicalField(name)
		value := reflect.ValueOf(r.data).Field(index)
		reflect.ValueOf(data).Elem().Field(index).Set(value)
		reflect.ValueOf(baseline).Elem().Field(index).Set(cloneSnapshotValue(value))
	}
}
