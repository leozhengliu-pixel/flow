package store

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestDocumentCreateDuringAPIKeyUsePublication(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	key := domain.APIKey{ID: "document-create-usage-key", CreatorID: viewer, Scopes: []string{"read"}}
	if err := f.MutateWorkspace(WithColdWork(ctx, "document snapshot fixture"), workspace, "test.api_key_seed", key.ID, nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const id = "document-create-with-key-use"
	at := time.Now().UTC()
	used := false
	// Commit usage after the document commits to SQL and before it is installed.
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
		created := tx.metadataCommitStamps[workspace]
		if created == nil || tx.context().Value(pausedCommitKey{}) == nil {
			return
		}
		if err := f.writeAPIKeyUse(ctx, apiKeyUse{workspace: workspace, keyID: key.ID, at: at}); err != nil {
			t.Fatal(err)
		}
		stamp, err := readMetadataStamp(ctx, f.db, workspace)
		if err != nil || stamp.revision != created.value.revision+1 {
			t.Fatalf("document commit %v, usage commit %v: %v", created.value, stamp, err)
		}
		used = true
	}})
	defer f.db.commitHooks.Store(nil)
	projectLinkWrite(t, func(ctx context.Context) error {
		return projectLinkCreate(f.SQLiteStore, workspace, id, nil, at)(context.WithValue(ctx, pausedCommitKey{}, true))
	})
	if !used {
		t.Fatal("API key use did not run between document commit and publication")
	}
	read, err := f.BeginDocumentRead(ctx, workspace, viewer, nil, DocumentReadRequest{
		Ref: id, PointPolicy: true, AuthorizationOnly: true, ProjectionFallback: true, SkipProjects: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != id {
		t.Fatalf("%s authorization missed the newly committed document", read.Origin())
	}
}

// A generation with an unknown stamp that orders after a commit it does not
// contain must not vouch for SQL once that commit's own publication is
// dropped, and a writer deriving from it must reload.
func TestUnknownGenerationDroppingCommitIsBehind(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	base, err := readMetadataStamp(ctx, f.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	fork := func(stamp, committed copyStamp) *metadataLogicalSource {
		t.Helper()
		source, err := f.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		candidate, err := source.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := candidate.setPublicationStamp(stamp, committed, false, false); err != nil {
			t.Fatal(err)
		}
		return candidate
	}
	at := func(revision int64) copyStamp { return copyStamp{workspaceID: base.workspaceID, revision: revision} }
	pending, patched := at(base.revision+1), at(base.revision+2)
	// A patch of the generation at base orders at patched, after the pending
	// commit it lacks.
	f.installMetadataLogicalSource(workspace, fork(at(-1), patched))
	if f.installedGenerationBehind(workspace, patched) || !f.installedGenerationBehind(workspace, at(base.revision+3)) {
		t.Fatal("an unknown generation must vouch for exactly the revision its publication committed")
	}
	if err := checkDirectorySource(f.metadataResidency.logical[workspace], at(base.revision+3)); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatal("readers accepted an unknown generation that trails SQL", err)
	}
	// The pending commit's own publication arrives late and is dropped.
	f.installMetadataLogicalSource(workspace, fork(pending, pending))
	installed := f.metadataResidency.logical[workspace]
	if installed.Stamp() != at(-1) || !installed.behind.Load() {
		t.Fatal("the generation that dropped a commit it lacks still vouches for SQL")
	}
	if !f.installedGenerationBehind(workspace, patched) {
		t.Fatal("a writer would derive from a generation that lacks a commit")
	}
	if err := checkDirectorySource(installed, patched); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatal("readers accepted a generation that lacks a commit", err)
	}
}

func TestDocumentReadsRecoverSQLSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	fixtureCtx := WithColdWork(ctx, "document snapshot fixture")
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	id := idgen.New("document-snapshot-")
	if err := f.MutateWorkspace(fixtureCtx, workspace, "test.document_seed", id, nil, func(data *domain.Bootstrap) error {
		data.Documents = []domain.Document{{
			ID: id, SlugID: id + "-old", Title: "Old title", Content: "Old body",
			Version: 1, ContentVersion: 1, Creator: data.Viewer,
			TeamIDs:   []string{data.Teams[0].ID},
			Revisions: []domain.DocumentRevision{{ID: id + "-first", Content: "First revision"}},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	before, epoch, err := f.accessStampAndEpoch(ctx, workspace)
	if err != nil || epoch == "" || view.metadataResidency.logical[workspace].Stamp() != before {
		t.Fatal("fixture did not pin the installed revision and policy epoch", err)
	}
	writeDoc := func(change func(*domain.Document)) copyStamp {
		t.Helper()
		if err := f.MutateWorkspace(fixtureCtx, workspace, "test.document_edit", id, nil, func(data *domain.Bootstrap) error {
			change(&data.Documents[0])
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		stamp, currentEpoch, err := f.accessStampAndEpoch(ctx, workspace)
		if err != nil || stamp == before || currentEpoch != epoch {
			t.Fatal("document edit did not advance only the metadata revision", stamp, currentEpoch, err)
		}
		return stamp
	}
	ref := id + "-new"
	after := writeDoc(func(doc *domain.Document) {
		doc.SlugID, doc.Title, doc.Content = ref, "New title", "New body"
		doc.Version, doc.ContentVersion = 2, 2
		doc.Revisions = append([]domain.DocumentRevision{{ID: id + "-second", Content: "Second revision"}}, doc.Revisions...)
	})

	t.Run("detail with caller snapshot", func(t *testing.T) {
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: workspace, reader: tx})
		read, err := view.BeginDocumentDetailRead(snapshot, workspace, viewer, nil, DocumentReadRequest{Ref: ref, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		docs := read.Data.Documents
		if len(docs) != 1 || docs[0].Content != "New body" || read.WorkspaceRevision() != strconv.FormatInt(after.revision, 10) {
			t.Fatal("detail did not select the document from the caller's SQL snapshot")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal("detail closed the caller's SQL snapshot", err)
		}
	})

	t.Run("history authorization for new alias", func(t *testing.T) {
		read, err := view.BeginDocumentRead(ctx, workspace, viewer, nil, DocumentReadRequest{
			Ref: ref, ReadOnly: true, Trash: true, AuthorizationOnly: true, ProjectionFallback: true, SkipProjects: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != id {
			t.Fatal("history authorization missed the document's current alias")
		}
	})

	t.Run("auxiliary history for new alias", func(t *testing.T) {
		read, err := view.BeginDocumentAuxiliaryRead(ctx, workspace, viewer, nil, DocumentAuxiliaryReadRequest{Ref: ref, History: true})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		docs := read.Data.Documents
		if len(docs) != 1 || len(docs[0].Revisions) != 2 || docs[0].Revisions[0].ID != id+"-second" {
			t.Fatal("auxiliary history missed a revision in the SQL snapshot")
		}
	})

	t.Run("attachment preflight refreshes the point source", func(t *testing.T) {
		point, err := view.BeginPointAuthorization(ctx, workspace, viewer, nil, "documents")
		if err != nil {
			t.Fatal(err)
		}
		defer point.Close()
		data, err := point.DocumentAuthorization(ctx, ref)
		if err != nil || len(data.Documents) != 1 || data.Documents[0].ID != id || data.Documents[0].Version != 2 {
			t.Fatal("point authorization did not select the current document header", err)
		}
		point.Close()
		read, err := view.BeginDocumentRead(ctx, workspace, viewer, nil, DocumentReadRequest{
			Ref: ref, AuthorizationOnly: true, PointPolicy: true, ProjectionFallback: true, SkipProjects: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if !read.InstalledSource() || read.stamp != after {
			t.Fatalf("attachment preflight used %s at %v, want the refreshed source at %v", read.Origin(), read.stamp, after)
		}
		docs := read.Data.Documents
		if len(docs) != 1 || docs[0].ID != id || docs[0].Content != "" || docs[0].Version != 2 {
			t.Fatal("attachment preflight did not select the current document header")
		}
		read.Close()
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("attachment preflight retained %d work bytes", used)
		}
	})

	t.Run("delivery after another commit", func(t *testing.T) {
		current := coldIncrementalReloadedView(t, f, workspace)
		summary, err := current.BeginDocumentDetailRead(ctx, workspace, viewer, nil, DocumentReadRequest{Ref: ref, ReadOnly: true, Summary: true, WireBody: true})
		if err != nil {
			t.Fatal(err)
		}
		defer summary.Close()
		if !summary.WireSummary || len(summary.Data.Documents) != 1 {
			t.Fatal("fixture did not select a wire summary")
		}
		doc := summary.Data.Documents[0]
		body, err := current.BeginDocumentCheckpointBase(ctx, workspace, id, doc.Version, doc.ContentVersion, false)
		if err != nil {
			t.Fatal(err)
		}
		defer body.Close()
		if body.Content != "New body" {
			t.Fatal("summary body does not match its version")
		}
		history, err := current.BeginDocumentRead(ctx, workspace, viewer, nil, DocumentReadRequest{Ref: ref, ReadOnly: true, AuthorizationOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer history.Close()
		auxiliary, err := current.BeginDocumentAuxiliaryRead(ctx, workspace, viewer, nil, DocumentAuxiliaryReadRequest{Ref: ref, History: true})
		if err != nil {
			t.Fatal(err)
		}
		defer auxiliary.Close()
		page, _, err := history.LoadRevisionPage(ctx, ref, 0, 1)
		if err != nil || len(page) != 1 || page[0].Content != "Second revision" {
			t.Fatal("history page did not load its revision body", err)
		}
		writeDoc(func(doc *domain.Document) {
			doc.Content = "Later body"
			doc.Version, doc.ContentVersion = 3, 3
		})
		if newer, err := current.BeginDocumentCheckpointBase(ctx, workspace, id, doc.Version, doc.ContentVersion, false); !errors.Is(err, ErrDocumentCheckpointConflict) {
			if newer != nil {
				newer.Close()
			}
			t.Error("a newer body matched the earlier summary version", err)
		}
		checks := map[string]func(context.Context) error{
			"summary": summary.ValidateDetail,
			"history": history.ValidateAuthority,
			"auxiliary history": func(ctx context.Context) error {
				return auxiliary.LoadRevisionBodies(ctx, auxiliary.Data.Documents[0].Revisions[:1])
			},
		}
		for name, validate := range checks {
			if err := validate(ctx); err != nil {
				t.Errorf("%s refused after a content-only write: %v", name, err)
			}
		}
		if _, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, viewer); err != nil {
			t.Fatal(err)
		}
		for name, validate := range checks {
			if err := validate(ctx); !errors.Is(err, ErrResourceAccessChanged) {
				t.Errorf("%s accepted a changed policy: %v", name, err)
			}
		}
	})
}
