package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDirectoriesPinnedSnapshot(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	writer := openJournalScaleDatabase(t, config)
	workspace, viewer := writer.data.Workspace.URLKey, writer.data.Viewer.ID
	view, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	view.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const labelID = "directory-pinned-label"
	edit := func(name string) {
		t.Helper()
		if err := writer.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.directory_pinned", "", nil, func(data *domain.Bootstrap) error {
			data.Labels = []domain.IssueLabel{{ID: labelID, Name: name, Scope: "workspace", ResourceType: "issue"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	edit("before")
	before := view.MetadataWorkUsedForTesting()
	snap, err := view.BeginIssueReadSnapshot(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	pinned := snap.Context()
	baseline := view.MetadataWorkUsedForTesting()
	refuse := func(in context.Context, ws, user string, want error) {
		t.Helper()
		public, err := view.BeginPinnedPublicDirectory(in, ws, user, "teams")
		if public != nil || !errors.Is(err, want) {
			t.Fatalf("unexpected public directory=%t err=%v want=%v", public != nil, err, want)
		}
		page, err := view.BeginIssueLabelDirectoryRead(in, ws, user, nil, nil)
		if page != nil || !errors.Is(err, want) {
			t.Fatalf("unexpected label directory=%t err=%v want=%v", page != nil, err, want)
		}
		if got := view.MetadataWorkUsedForTesting(); got != baseline {
			t.Fatalf("refused directory held work %d, want %d", got, baseline)
		}
	}
	refuse(pinned, "other", viewer, ErrPeerSnapshotRequired)
	refuse(pinned, workspace, "", ErrAuthForbidden)
	refuse(pinned, workspace, "app_test", ErrAuthForbidden)
	binding := pinned.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	binding.stamp.revision++
	refuse(context.WithValue(pinned, issueRecordSQLSnapshotKey{}, binding), workspace, viewer, ErrPeerSnapshotRequired)
	held := pinned.Value(workspaceReadKey{}).(workspaceRead)
	held.reader = &sqlTx{database: view.db}
	refuse(context.WithValue(pinned, workspaceReadKey{}, held), workspace, viewer, ErrPeerSnapshotRequired)
	if _, err := view.BeginResourceDirectoryRead(pinned, workspace, viewer, nil, "initiatives", &writer.data); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Fatalf("accepted a projection from outside the snapshot: %v", err)
	}

	// A pinned reader must refuse real pressure without queuing for memory
	// while holding the only SQL connection. The pin remains usable once
	// the competing reservation goes away.
	_, releasePressure, err := view.tryAdmitAdditionalMetadataWork(budgetHoldContext(t), view.metadataResidency.work.limit-baseline-(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	for _, begin := range []func(context.Context, string, string, *domain.APIKey, *domain.Bootstrap) (*ResourceDirectoryRead, error){
		view.BeginLegacyLabelDirectoryRead, view.BeginIssueLabelDirectoryRead,
	} {
		attempt, stop := context.WithTimeout(pinned, 2*time.Second)
		dir, err := begin(attempt, workspace, viewer, nil, nil)
		expired := attempt.Err()
		stop()
		if expired != nil || dir != nil || !errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, context.DeadlineExceeded) {
			releasePressure()
			t.Fatalf("expected immediate work refusal, got directory=%t err=%v", dir != nil, err)
		}
	}
	releasePressure()
	if got := view.MetadataWorkUsedForTesting(); got != baseline {
		t.Fatalf("pressure refusal changed snapshot work from %d to %d", baseline, got)
	}

	// No installed generation covers the pin. A later commit must neither
	// leak through the SQL fallback nor force the reader to start over.
	edit("after")
	roster, err := view.BeginPinnedPublicDirectory(pinned, workspace, viewer, "users")
	if err != nil {
		t.Fatal(err)
	}
	defer roster.Close()
	users, err := roster.Users([]string{viewer})
	if err != nil || users[viewer].ID != viewer {
		t.Fatalf("missing directory principal: %v", err)
	}
	roster.FinishSQL()
	roster.Close()
	for _, page := range []bool{false, true} {
		var read *ResourceDirectoryRead
		if page {
			read, err = view.BeginIssueLabelDirectoryRead(pinned, workspace, viewer, nil, nil)
		} else {
			read, err = view.BeginLegacyLabelDirectoryRead(pinned, workspace, viewer, nil, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if !errors.Is(read.Validate(ctx), ErrPeerSnapshotRequired) {
			t.Fatal("directory accepted an unbound delivery check")
		}
		seen := 0
		if err := read.Visit(pinned, func(value *ResourceDirectoryValue) error {
			if value.Label.ID == labelID {
				seen++
				if value.Label.Name != "before" {
					t.Fatal("directory mixed an edit from after the pin into its page")
				}
			}
			return nil
		}); err != nil || seen != 1 {
			t.Fatalf("page=%t occurrences=%d err=%v", page, seen, err)
		}
		read.Close()
	}
	if _, err := snap.End(); err != nil {
		t.Fatalf("nested reader ended the request transaction: %v", err)
	}
	snap.Close()
	if got := view.MetadataWorkUsedForTesting(); got != before {
		t.Fatalf("directory retained work %d, want %d", got, before)
	}
}
