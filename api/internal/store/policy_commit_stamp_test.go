package store

import (
	"testing"

	"flow/api/internal/domain"
)

func TestScalePolicyCommitStamp(t *testing.T) {
	for _, writer := range []string{"scoped", "settings", "full"} {
		t.Run(writer, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			view := coldIncrementalReloadedView(t, f, ws)
			old, cost := view.workspaces[ws], view.metadataResidency.policy[ws]
			peer := coldIncrementalReloadedView(t, f, ws)
			team := f.data.Teams[0].ID
			scope := MetadataRecordScope{Write: []RecordKey{{Kind: "teams", ID: team}}}
			const key = "REV"
			if err := peer.MutateWorkspaceScoped(ctx, ws, "team.updated", team, nil, scope, func(data *domain.Bootstrap) error {
				data.Teams[0].Key = key
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			base, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil || !metadataStampPrecedes(view.metadataResidency.logical[ws].Stamp(), base) {
				t.Fatal("expected peer commit", err)
			}
			switch writer {
			case "scoped":
				err = view.MutateWorkspaceScoped(ctx, ws, "workspace.settings_updated", "", nil, MetadataRecordScope{Fields: []string{"workspaceSettings"}}, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RestrictFileUploads = true
					return nil
				})
			case "settings":
				id := f.data.Viewer.ID
				err = view.MutateUserSettings(ctx, ws, id, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
					v := data.UserSettings[id]
					v.UserID, v.Language = id, "fr"
					data.UserSettings[id] = v
					return nil
				})
			case "full":
				err = view.withColdFullMutation(ctx, ws, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
					data.Settings["policy-stamp"] = true
					return "", nil
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			final, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil || !metadataStampPrecedes(base, final) {
				t.Fatal("expected local commit", base, final, err)
			}
			source := view.metadataResidency.logical[ws]
			if !source.lacksCommit(final) {
				t.Error("partial source must retain evidence of the missing peer change")
			}
			policy, head, ok := view.residentStamp(ws)
			if !ok || head != 0 || policy != source.Stamp() || policy.revision != -1 || source.committedStamp() != final {
				t.Errorf("policy %v head %d source %v committed %v SQL %v", policy, head, source.Stamp(), source.committedStamp(), final)
			}
			for _, delayed := range []copyStamp{base, final} {
				if err := view.installResidentPolicy(ws, old, delayed, 42, cost); err != nil {
					t.Fatal(err)
				}
				if got, head, _ := view.residentStamp(ws); got != policy || head != 0 {
					t.Fatalf("delayed policy %v certified partial source at %v head %d", delayed, got, head)
				}
			}
			state, err := view.WorkspacePeerState(ctx, ws)
			if err != nil || state.Current {
				t.Errorf("partial policy current=%v err=%v", state.Current, err)
			}
			got, found, err := view.TeamRecordForWorkspace(ctx, ws, key)
			if err != nil || !found || got.ID != team {
				t.Errorf("team lookup by committed key: found=%v err=%v", found, err)
			}
			read, err := view.BeginIssueReadSnapshot(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			data := read.Context().Value(workspaceReadKey{}).(workspaceRead).metadata
			if teamReference(data.Teams, key, func(domain.Team) bool { return true }) != team {
				t.Error("issue snapshot did not use the committed team key")
			}
		})
	}
}

func TestColdFullInstallKeepsNewerCopy(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	var winner *metadataLogicalSource
	SetColdInstallHookForTesting(func() {
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		tx.queueCacheRevision(ws, cacheKindMetadata)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := view.reloadResidentWorkspaceLogical(ctx, ws, true); err != nil {
			t.Fatal(err)
		}
		winner = view.metadataResidency.logical[ws]
	})
	defer SetColdInstallHookForTesting(nil)
	err := view.withColdFullMutation(ctx, ws, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
		data.Settings["policy-stamp"] = true
		return "", nil
	})
	if err != nil || winner == nil || view.metadataResidency.logical[ws] != winner {
		t.Fatalf("newer copy did not survive full install: %v", err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "newer copy")
}

func checkPolicyReloads(t *testing.T, f scaleFixture, view *SQLiteStore, ws string, want int64) {
	t.Helper()
	reloads := func() int64 { return residentReloadIncrementals.Load() + residentReloadFulls.Load() }
	before := reloads()
	for range 2 {
		if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil || view.WorkspaceUnpublished(ws) {
			t.Fatalf("refresh left the policy marked: %v", err)
		}
	}
	if got := reloads() - before; got != want {
		t.Fatalf("policy reloads = %d, want %d", got, want)
	}
	coldIncrementalAssertExact(t, f, view, ws, "policy refresh")
}

func TestPolicySourceKeepsPartialInstallMarked(t *testing.T) {
	for _, mode := range []string{"same commit", "behind", "single writer"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			r := view.metadataResidency
			base := r.logical[ws]
			policy, cost := view.workspaces[ws], r.policy[ws]
			fork := func() *metadataLogicalSource {
				t.Helper()
				next, err := base.Transform(ctx, func(_ string, n metadataLogicalNode) (metadataAggregateNode, bool, error) {
					return metadataAggregateStoredNode{n}, false, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return next
			}
			candidate := fork()
			tx := beginFenceTx(t, view)
			defer tx.Rollback()
			tx.queueCacheRevision(ws, cacheKindMetadata)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			commit, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil || !metadataStampPrecedes(base.Stamp(), commit) {
				t.Fatal("expected a later policy commit", err)
			}
			candidate.stampCommitted(commit, true, false, false)
			if mode != "single writer" {
				writerPeerChange(t, f, ws, 1)
				// An intervening install can carry the same shard sum, or
				// have already been marked behind at an earlier revision.
				other := fork()
				if mode == "same commit" {
					other.stampCommitted(commit, false, false, false)
				} else {
					other.stampCommitted(base.Stamp(), false, true, false)
				}
				view.installLogicalCandidate(ws, other, base, nil)
			}
			if err := view.installResidentPolicySource(ws, policy, commit, 0, cost, true, candidate); err != nil {
				candidate.Release()
				t.Fatal(err)
			}
			if mode == "single writer" {
				if view.WorkspaceUnpublished(ws) {
					t.Fatal("an ordinary write left a mark")
				}
				checkPolicyReloads(t, f, view, ws, 0)
				return
			}
			got, head, _ := view.residentStamp(ws)
			current := r.logical[ws]
			if !view.WorkspaceUnpublished(ws) || !current.behind.Load() || current.Stamp().revision >= 0 || current.committedStamp() != commit || got.revision >= 0 || head != 0 {
				t.Fatalf("policy %v head %d source %v committed %v behind %v", got, head, current.Stamp(), current.committedStamp(), current.behind.Load())
			}
			checkPolicyReloads(t, f, view, ws, 1)
		})
	}
}

func TestStagedPolicyMarksInterveningInstall(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	r := view.metadataResidency
	staged, sampled, cost := view.workspaces[ws], r.stamps[ws], r.policy[ws]
	writerPeerChange(t, f, ws, 1)
	if err := view.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	current := r.logical[ws]
	if !metadataStampPrecedes(sampled, current.Stamp()) || view.WorkspaceUnpublished(ws) {
		t.Fatal("expected an exact install after staging")
	}
	writerPeerChange(t, f, ws, 2)
	if err := view.installResidentPolicy(ws, staged, sampled, stagedPolicyHead, cost); err != nil {
		t.Fatal(err)
	}
	if r.logical[ws] != current || !current.behind.Load() || !view.WorkspaceUnpublished(ws) {
		t.Fatal("the intervening install must stay in place and require a refresh")
	}
	checkPolicyReloads(t, f, view, ws, 1)
}

func TestLogicalWinnerKeepsMissedInstall(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	r := view.metadataResidency
	base := r.logical[ws]
	candidate, err := base.Transform(ctx, func(_ string, n metadataLogicalNode) (metadataAggregateNode, bool, error) {
		return metadataAggregateStoredNode{n}, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tx := beginFenceTx(t, view)
	defer tx.Rollback()
	tx.queueCacheRevision(ws, cacheKindMetadata)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	commit, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil || !metadataStampPrecedes(base.Stamp(), commit) {
		t.Fatal("expected a later writer commit", err)
	}
	candidate.stampCommitted(commit, true, false, false)
	// Another publication is missed between the final stamp check and
	// the writer's swap. Its revision is unknown to the installed image.
	writerPeerChange(t, f, ws, 1)
	missed := issueCreateSession{store: view, workspace: ws, workspaceID: f.data.Workspace.ID}
	if err := missed.commitFailure(ctx, true, ErrConcurrentWrite); err != nil {
		t.Fatal(err)
	}
	view.installMetadataLogicalSource(ws, candidate)
	policy, head, _ := view.residentStamp(ws)
	if r.logical[ws] != candidate || candidate.committedStamp() != commit || candidate.Stamp().revision >= 0 || !candidate.behind.Load() || !view.WorkspaceUnpublished(ws) || policy.revision >= 0 || head != 0 {
		t.Fatalf("winner %v policy %v head %d behind %v", candidate.Stamp(), policy, head, candidate.behind.Load())
	}
	checkPolicyReloads(t, f, view, ws, 1)
}
