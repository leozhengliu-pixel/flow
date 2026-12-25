package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const orderedAttachmentID = "ordered-file"

// attachWithoutLock commits and installs one attachment. The writer never
// takes writeMu, so it can finish inside another writer's critical section.
func attachWithoutLock(t *testing.T, ctx context.Context, view *SQLiteStore, ws string) {
	t.Helper()
	if view.writeMu.TryLock() {
		view.writeMu.Unlock()
		t.Fatal("the policy writer must hold the installation lock")
	}
	attachRecord(t, ctx, view, ws, orderedAttachmentID)
}

func attachRecord(t *testing.T, ctx context.Context, view *SQLiteStore, ws, id string) {
	t.Helper()
	if err := view.AppendDocumentAttachment(ctx, ws, fencedAttachmentID, id, func(data *domain.Bootstrap) error {
		return appendFencedFile(t, data, id)
	}); err != nil {
		t.Fatal("attachment", err)
	}
}

func requireStrictPolicy(data *domain.Bootstrap) {
	data.WorkspaceSettings.RequireTwoFactor = true
	data.WorkspaceSettings.HIPAACompliance = true
}

// checkCommittedPolicy runs right after the settings write answered. Sign-in
// rules are read from the installed policy without a refresh, so it must hold
// the commit at once. The two changes are only certified together by SQL.
func checkCommittedPolicy(t *testing.T, f scaleFixture, view *SQLiteStore, ws string) {
	t.Helper()
	strict := func() bool {
		data, ok := view.WorkspaceSettingsMetadata(ws)
		return ok && data.WorkspaceSettings.RequireTwoFactor && data.WorkspaceSettings.HIPAACompliance
	}
	source := view.metadataResidency.logical[ws]
	stamp, head, _ := view.residentStamp(ws)
	if !strict() {
		t.Errorf("committed rules are not in force: policy %v, copy %v committed %v behind %v, unpublished %v", stamp, source.Stamp(), source.committedStamp(), source.behind.Load(), view.WorkspaceUnpublished(ws))
	}
	if !source.behind.Load() || !view.WorkspaceUnpublished(ws) {
		t.Errorf("copy %v lost its refresh requirement", source.Stamp())
	}
	if !t.Failed() && (stamp.revision >= 0 || head != 0) {
		t.Errorf("policy %v head %d certifies a copy that lacks a commit", stamp, head)
	}
	if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil || view.WorkspaceUnpublished(ws) {
		t.Fatal("refresh", err)
	}
	if !strict() {
		t.Error("the refresh did not restore the committed rules")
	}
	got := coldIncrementalAssertExact(t, f, view, ws, "policy and attachment")
	if !slices.ContainsFunc(got.Documents, func(d domain.Document) bool {
		return d.ID == fencedAttachmentID && slices.ContainsFunc(d.Attachments, func(a domain.Attachment) bool { return a.ID == orderedAttachmentID })
	}) {
		t.Error("missing attachment after refresh")
	}
}

// A record write from the same base can commit and install while a full
// writer prepares its policy. The policy still belongs to a later commit.
func TestFullPolicyFollowsRecordInstall(t *testing.T) {
	for _, mode := range []string{"exact", "behind"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws, ctx := attachmentFenceFixture(t)
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if mode == "behind" {
				// The record write before this one already missed a commit.
				writerPeerChange(t, f, ws, 1)
				attachRecord(t, ctx, view, ws, "earlier-file")
				if !view.metadataResidency.logical[ws].behind.Load() {
					t.Fatal("expected a partial copy")
				}
			}
			var base *metadataLogicalSource
			err := view.withColdFullMutation(ctx, ws, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
				if base == nil {
					base = view.metadataResidency.logical[ws]
					attachWithoutLock(t, ctx, view, ws)
					current := view.metadataResidency.logical[ws]
					if current == base || mode == "exact" && (current.Stamp().revision < 0 || current.behind.Load()) {
						t.Fatal("expected an attachment install", current.Stamp())
					}
				}
				requireStrictPolicy(data)
				return "", nil
			})
			if err != nil {
				t.Fatal(err)
			}
			checkCommittedPolicy(t, f, view, ws)
		})
	}
}

// A record write can commit and install between a policy commit and its
// installation. The earlier revision still holds the only new policy.
func TestPolicyInstallAfterLaterRecord(t *testing.T) {
	const event = "workspace_preferences.updated"
	payload := map[string]bool{"requireTwoFactor": true, "hipaaCompliance": true}
	change := func(data *domain.Bootstrap) error {
		requireStrictPolicy(data)
		return nil
	}
	for _, mode := range []string{"scoped", "unknown policy"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws, ctx := attachmentFenceFixture(t)
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			scope := MetadataRecordScope{Fields: []string{"workspaceSettings"}}
			if mode == "unknown policy" {
				// An earlier policy was installed without a certified stamp.
				writerPeerChange(t, f, ws, 1)
				if err := view.MutateWorkspaceScoped(ctx, ws, event, "workspace", payload, scope, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RestrictFileUploads = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if stamp, _, _ := view.residentStamp(ws); stamp.revision >= 0 {
					t.Fatal("expected an unknown policy stamp", stamp)
				}
			}
			attached := false
			prior := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
				if !attached && tx.metadataCommitStamps[ws] != nil {
					attached = true
					attachWithoutLock(t, ctx, view, ws)
				}
			}})
			defer f.db.commitHooks.Store(prior)
			err := view.MutateWorkspaceScoped(ctx, ws, event, "workspace", payload, scope, change)
			f.db.commitHooks.Store(prior)
			if err != nil || !attached {
				t.Fatal("settings write", attached, err)
			}
			checkCommittedPolicy(t, f, view, ws)
		})
	}
	// The settings page publishes from a snapshot taken after its commit.
	t.Run("snapshot", func(t *testing.T) {
		f, view, ws, ctx := attachmentFenceFixture(t)
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		committed, attached := false, false
		SetColdInstallHookForTesting(func() { committed = true })
		defer SetColdInstallHookForTesting(nil)
		observed := WithSQLStatementObserver(WithColdWork(ctx, "settings page"), func(query string) {
			// The last read of the publication fixes its journal head.
			if committed && !attached && strings.Contains(query, "FROM workspace_record_journal_heads") {
				attached = true
				attachWithoutLock(t, ctx, view, ws)
			}
		})
		if err := view.MutateWorkspace(observed, ws, event, "workspace", payload, change); err != nil || !attached {
			t.Fatal("settings write", attached, err)
		}
		checkCommittedPolicy(t, f, view, ws)
	})
}
