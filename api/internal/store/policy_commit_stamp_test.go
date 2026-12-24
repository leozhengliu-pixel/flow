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
