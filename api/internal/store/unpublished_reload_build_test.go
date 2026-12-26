package store

import (
	"errors"
	"strings"
	"testing"
)

// A write of this server commits while the last attempt of a refresh is built
// from an older snapshot. Whether the write reached the installed copy or
// not, the older image must not replace that copy or clear its mark.
func TestOlderBuildKeepsLocalCommit(t *testing.T) {
	for _, installed := range []bool{false, true} {
		for _, peer := range []bool{false, true} {
			for _, full := range []bool{false, true} {
				name := map[bool]string{false: "not installed", true: "installed"}[installed] +
					map[bool]string{false: "/ordinary", true: "/peer"}[peer] + map[bool]string{false: "/incremental", true: "/full"}[full]
				t.Run(name, func(t *testing.T) {
					f, view, workspace := coldIncrementalFixture(t)
					if full {
						forgetColdPublications(view.metadataResidency, workspace)
					}
					start, applied, _ := view.residentStamp(workspace)
					base, err := view.retainMetadataLogicalSource(t.Context(), workspace)
					if err != nil {
						t.Fatal(err)
					}
					defer base.Release()
					writerPeerChange(t, f, workspace, 0)
					var builds int
					var local copyStamp
					hook := func() {
						builds++
						writerPeerChange(t, f, workspace, builds)
						if builds != 3 {
							return
						}
						// The commit above stands for one of this server's own.
						if local, err = readMetadataStamp(t.Context(), view.db, workspace); err != nil {
							t.Fatal(err)
						}
						if !installed {
							session := issueCreateSession{store: view, workspace: workspace, workspaceID: f.data.Workspace.ID}
							if err := session.commitFailure(t.Context(), true, errors.New("installation failed")); err != nil {
								t.Fatal(err)
							}
							return
						}
						next, err := base.Transform(t.Context(), func(_ string, n metadataLogicalNode) (metadataAggregateNode, bool, error) {
							return metadataAggregateStoredNode{n}, false, nil
						})
						if err != nil {
							t.Fatal(err)
						}
						if err := next.setPublicationStamp(copyStamp{workspaceID: local.workspaceID, revision: -1}, local, false, false); err != nil {
							t.Fatal(err)
						}
						view.installLogicalCandidate(workspace, next, base, nil)
					}
					residentReloadBeforeInstall.Store(&hook)
					defer residentReloadBeforeInstall.Store(nil)
					var trace WorkspaceReloadTrace
					ctx := WithWorkspaceReloadTrace(t.Context(), &trace)
					if peer {
						ctx = WithPeerInstall(ctx)
					}
					err = view.ReloadWorkspace(ctx, workspace)
					residentReloadBeforeInstall.Store(nil)
					now, head, _ := view.residentStamp(workspace)
					current, currentErr := view.retainMetadataLogicalSource(t.Context(), workspace)
					if currentErr != nil {
						t.Fatal(currentErr)
					}
					defer current.Release()
					t.Logf("builds=%d deltas=%d full=%d start=%d local=%d now=%d committed=%d marked=%t err=%v", builds, trace.DeltaAttempts, trace.FullAttempts,
						start.revision, local.revision, now.revision, current.committedStamp().revision, view.WorkspaceUnpublished(workspace), err)
					if builds < 3 {
						t.Fatal("the local commit did not meet the last attempt")
					}
					switch {
					case now.revision >= local.revision && !view.WorkspaceUnpublished(workspace):
						// A refresh that ends with the commit in the copy may clear the mark.
					case !installed && !view.WorkspaceUnpublished(workspace):
						t.Fatal("the older image cleared the mark of a commit it does not contain")
					case !installed && (now != start || head != applied || current != base):
						t.Fatal("the older image replaced the marked copy")
					case installed && metadataStampPrecedes(current.committedStamp(), local):
						t.Fatal("the older image replaced the copy that has the local commit")
					}
					if err := view.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
					if err := view.ReloadWorkspace(ctx, workspace); err != nil {
						t.Fatal(err)
					}
					if view.WorkspaceUnpublished(workspace) {
						t.Fatal("the refresh left the copy marked")
					}
					coldIncrementalAssertExact(t, f, view, workspace, strings.ReplaceAll(name, "/", " "))
				})
			}
		}
	}
}
