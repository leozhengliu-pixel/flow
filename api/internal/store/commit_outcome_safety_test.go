package store

import (
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestStandaloneExecUnknownCommitOutcome(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()

	failCommit := func() func() {
		prior := f.db.commitHooks.Swap(&commitHooks{
			commitAnswer: func(*sqlTx) error { return driver.ErrBadConn },
		})
		return func() { f.db.commitHooks.Store(prior) }
	}

	t.Run("FinishFileUpload", func(t *testing.T) {
		upload := FileUpload{
			ID: "tok-finish-unknown", WorkspaceKey: workspace, UserID: f.data.Viewer.ID,
			ObjectKey: "obj-finish-unknown.txt", Filename: "a.txt", ContentType: "text/plain",
			ExpectedSize: 5, Purpose: "asset", ExpiresAt: now.Add(time.Hour),
		}
		if err := f.CreateFileUpload(ctx, upload, FileUploadQuota{}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := f.BeginFileUpload(ctx, upload.ID, now); err != nil {
			t.Fatal(err)
		}
		restore := failCommit()
		err := f.FinishFileUpload(ctx, upload.ID, true, 5, now)
		restore()
		if !errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("FinishFileUpload returned %v, want ErrCommitOutcomeUnknown", err)
		}
		// Unmatched transition rolls back before COMMIT and does not report unknown.
		restore = failCommit()
		err = f.FinishFileUpload(ctx, upload.ID, true, 5, now)
		restore()
		if !errors.Is(err, ErrFileUploadBusy) || errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("unmatched FinishFileUpload returned %v, want ErrFileUploadBusy", err)
		}
	})

	t.Run("ClaimAndReleaseFileUpload", func(t *testing.T) {
		upload := FileUpload{
			ID: "tok-claim-unknown", WorkspaceKey: workspace, UserID: f.data.Viewer.ID,
			ObjectKey: "obj-claim-unknown.txt", Filename: "b.txt", ContentType: "text/plain",
			ExpectedSize: 4, Purpose: "issue:1", ExpiresAt: now.Add(time.Hour),
		}
		if err := f.CreateFileUpload(ctx, upload, FileUploadQuota{}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := f.BeginFileUpload(ctx, upload.ID, now); err != nil {
			t.Fatal(err)
		}
		if err := f.FinishFileUpload(ctx, upload.ID, true, 4, now); err != nil {
			t.Fatal(err)
		}
		restore := failCommit()
		_, err := f.ClaimCompletedFileUpload(ctx, upload.ID, now)
		restore()
		if !errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("ClaimCompletedFileUpload returned %v, want ErrCommitOutcomeUnknown", err)
		}
		restore = failCommit()
		err = f.ReleaseFileUpload(ctx, upload.ID, now)
		restore()
		if !errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("ReleaseFileUpload returned %v, want ErrCommitOutcomeUnknown", err)
		}
	})

	t.Run("RecordStoredUpload", func(t *testing.T) {
		upload := FileUpload{
			WorkspaceKey: workspace, UserID: f.data.Viewer.ID,
			ObjectKey: "workspace_logo_unknown.png", Filename: "logo.png",
			ContentType: "image/png", ActualSize: 16, Purpose: FileUploadPurposeWorkspaceLogo,
		}
		restore := failCommit()
		err := f.RecordStoredUpload(ctx, upload, now)
		restore()
		if !errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("RecordStoredUpload returned %v, want ErrCommitOutcomeUnknown", err)
		}
	})

	t.Run("AddCodingArtifact", func(t *testing.T) {
		artifact := domain.CodingArtifact{
			ID: "art-unknown-1", SessionID: "sess-unknown-1", Kind: "screenshot",
			Label: "after", ContentType: "image/png", SizeBytes: 10, CreatedAt: now,
		}
		restore := failCommit()
		err := f.AddCodingArtifact(ctx, workspace, artifact, "coding_artifact_unknown_1.png")
		restore()
		// The stored row answers the question that the lost COMMIT left open.
		if err != nil {
			t.Fatalf("AddCodingArtifact returned %v after its row was stored", err)
		}
		// Duplicate insert on an already stored artifact remains idempotent.
		if err := f.AddCodingArtifact(ctx, workspace, artifact, "coding_artifact_unknown_1.png"); err != nil {
			t.Fatalf("duplicate AddCodingArtifact returned %v, want nil", err)
		}
	})

	t.Run("FinishPersonalDataExport", func(t *testing.T) {
		job, created, err := f.CreatePersonalDataExport(ctx, f.data.Viewer.ID, now, time.Hour, 10)
		if err != nil || !created {
			t.Fatalf("CreatePersonalDataExport created=%t err=%v", created, err)
		}
		if started, err := f.StartPersonalDataExport(ctx, job.ID); err != nil || !started {
			t.Fatalf("StartPersonalDataExport started=%t err=%v", started, err)
		}
		restore := failCommit()
		err = f.FinishPersonalDataExport(ctx, job.ID, "export-unknown.zip", 42, "", now, now.Add(time.Hour))
		restore()
		if !errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("FinishPersonalDataExport returned %v, want ErrCommitOutcomeUnknown", err)
		}
		restore = failCommit()
		err = f.FinishPersonalDataExport(ctx, job.ID, "export-unknown.zip", 42, "", now, now.Add(time.Hour))
		restore()
		if !errors.Is(err, ErrPersonalDataExportGone) || errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("unmatched FinishPersonalDataExport returned %v, want ErrPersonalDataExportGone", err)
		}
	})
}

func TestConfirmedCommitInstallFailureKeepsSuccess(t *testing.T) {
	t.Run("scoped-policy-budget", func(t *testing.T) {
		f, view, workspace := coldIncrementalFixture(t)
		ctx := t.Context()
		savedLimit := view.metadataResidency.policyLimit
		defer func() {
			view.metadataResidency.mu.Lock()
			view.metadataResidency.policyLimit = savedLimit
			view.metadataResidency.mu.Unlock()
		}()
		prior := f.db.commitHooks.Swap(&commitHooks{
			afterCommit: func(tx *sqlTx) {
				if tx.metadataCommitStamps[workspace] != nil {
					view.metadataResidency.mu.Lock()
					view.metadataResidency.policyLimit = 1
					view.metadataResidency.mu.Unlock()
				}
			},
		})
		defer f.db.commitHooks.Store(prior)
		err := view.MutateWorkspaceScoped(ctx, workspace, "workspace.settings_updated", workspace, nil,
			MetadataRecordScope{Fields: []string{"workspaceSettings"}},
			func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.RequireTwoFactor = !data.WorkspaceSettings.RequireTwoFactor
				return nil
			})
		if err != nil {
			t.Fatalf("confirmed scoped policy commit returned failure: %v", err)
		}
		if !view.WorkspaceUnpublished(workspace) {
			t.Fatal("confirmed commit whose install failed did not mark workspace unpublished")
		}
		view.metadataResidency.mu.Lock()
		view.metadataResidency.policyLimit = savedLimit
		view.metadataResidency.mu.Unlock()
		if err := view.RefreshUnpublishedWorkspace(ctx, workspace); err != nil {
			t.Fatalf("refresh after missed install failed: %v", err)
		}
		if view.WorkspaceUnpublished(workspace) {
			t.Fatal("workspace remained unpublished after refresh")
		}
	})

	t.Run("legacy-publication-policy-budget", func(t *testing.T) {
		f := legacyPublicationSetup(t, false)
		candidate, _ := legacyPublicationCandidate(t, f)
		f.view.writeMu.Lock()
		defer f.view.writeMu.Unlock()
		tx := legacyActorWriteBegin(t, f.f)
		defer tx.Rollback()
		publication, err := f.view.prepareLegacyResidentPublication(t.Context(), tx, f.workspace, candidate, f.base, true, false)
		if err != nil {
			candidate.Release()
			t.Fatal(err)
		}
		defer publication.Close()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		savedLimit := f.view.metadataResidency.policyLimit
		f.view.metadataResidency.mu.Lock()
		f.view.metadataResidency.policyLimit = 1
		f.view.metadataResidency.mu.Unlock()
		defer func() {
			f.view.metadataResidency.mu.Lock()
			f.view.metadataResidency.policyLimit = savedLimit
			f.view.metadataResidency.mu.Unlock()
		}()
		if err := publication.Install(); err != nil {
			t.Fatalf("legacy publication Install after confirmed commit returned %v, want nil", err)
		}
		if !f.view.WorkspaceUnpublished(f.workspace) {
			t.Fatal("failed legacy publication install did not mark workspace unpublished")
		}
	})

	t.Run("commit-checked-install-error", func(t *testing.T) {
		f, _, workspace := coldIncrementalFixture(t)
		ctx := t.Context()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		tx.queueCacheRevision(workspace, cacheKindMetadata)
		tx.captureMetadataCommitStamp(workspace)
		err = tx.commitChecked(func() error { return ErrMetadataWorkBudget }, nil)
		if err != nil {
			t.Fatalf("commitChecked returned post-commit install error %v, want nil", err)
		}
		if !f.WorkspaceUnpublished(workspace) {
			t.Fatal("commitChecked post-commit install failure did not mark workspace unpublished")
		}
	})
}

func TestIssueUncertainCommitKeepsUnknownSentinel(t *testing.T) {
	t.Run("issueRowWrite", func(t *testing.T) {
		f := newIssueRowFixture(t)
		calls := 0
		prior := f.view.db.commitHooks.Swap(&commitHooks{
			commitAnswer: func(*sqlTx) error {
				calls++
				return driver.ErrBadConn
			},
		})
		defer f.view.db.commitHooks.Store(prior)
		title := "Uncertain title"
		_, err := f.update(f.ctx, domain.IssueUpdateInput{Title: &title}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			issue.Title = title
			return nil
		})
		if !errors.Is(err, ErrCommitOutcomeUnknown) || !errors.Is(err, errIssueUpdateUncertain) {
			t.Fatalf("issueRowWrite uncertain commit returned %v, want ErrCommitOutcomeUnknown", err)
		}
		if errors.Is(err, ErrDatabaseWriteBusy) || IsDatabaseConnectionError(err) || calls != 1 {
			t.Fatalf("calls=%d busy=%t conn=%t err=%v", calls, errors.Is(err, ErrDatabaseWriteBusy), IsDatabaseConnectionError(err), err)
		}
		if !f.view.WorkspaceUnpublished(f.workspace) {
			t.Fatal("uncertain issue row write did not mark workspace unpublished")
		}
	})

	t.Run("issueCreateAndDeleteSession", func(t *testing.T) {
		p := newIssueCreateFixture(t)
		ctx := p.bind(t)
		create := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
		err := create.commitFailure(ctx, false, driver.ErrBadConn)
		if !errors.Is(err, ErrCommitOutcomeUnknown) || !errors.Is(err, errIssueCreateUncertain) || IsDatabaseConnectionError(err) {
			t.Fatalf("issueCreateSession commitFailure returned %v, want ErrCommitOutcomeUnknown", err)
		}
		del := issueDeleteSession{issueCreateSession: create}
		err = del.commitFailure(ctx, false, driver.ErrBadConn)
		if !errors.Is(err, ErrCommitOutcomeUnknown) || !errors.Is(err, errIssueDeleteUncertain) || IsDatabaseConnectionError(err) {
			t.Fatalf("issueDeleteSession commitFailure returned %v, want ErrCommitOutcomeUnknown", err)
		}
	})
}
