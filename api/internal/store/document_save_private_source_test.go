package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A local summary wins after a peer write. The exact historical input
// is either the previous install or the result of a concurrent reload.
func TestDocumentSavePrivateSource(t *testing.T) {
	modes := []string{"save", "expired", "policy", "pruned", "epoch", "unknown-save", "unknown-expired", "unknown-policy", "unknown-pruned", "unknown-epoch", "unknown-workspace", "unknown-head"}
	for _, mode := range modes {
		if strings.HasPrefix(mode, "unknown-") {
			modes = append(modes, "prior-"+mode)
		}
	}
	for _, name := range modes {
		mode := strings.TrimPrefix(name, "prior-")
		priorInstall := name != mode
		t.Run(name, func(t *testing.T) {
			f, peer, _, ws := completeProjectInsertFixture(t)
			ctx, id := t.Context(), f.data.Workspace.ID
			_, token, err := f.createSession(ctx, f.data.Viewer)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "expired" || mode == "unknown-expired" {
				if _, err := f.db.ExecContext(ctx, "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Unix(1000, 0)), tokenHash(token)); err != nil {
					t.Fatal(err)
				}
			}
			view := coldIncrementalReloadedView(t, f, ws)
			edit := summaryEditContext(ctx, f.data.Viewer)
			if err := editSummary(edit, peer, ws, "first", nil); err != nil {
				t.Fatal(err)
			}
			if priorInstall {
				// Keep the last installed directory, without a competing
				// peer build to replace it with a private prefix.
				if err := editSummary(edit, view, ws, "winner", nil); err != nil {
					t.Fatal(err)
				}
			} else {
				hook := func() {
					residentReloadBeforeInstall.Store(nil)
					if err := editSummary(edit, view, ws, "winner", nil); err != nil {
						t.Fatal(err)
					}
				}
				prior := residentReloadBeforeInstall.Swap(&hook)
				defer residentReloadBeforeInstall.Store(prior)
				if err := view.tryReloadKnownPublication(WithPeerInstall(ctx), ws, true); !errors.Is(err, errResidentReloadRace) {
					t.Fatal("expected a raced peer installation", err)
				}
				residentReloadBeforeInstall.Store(prior)
			}
			key := coldLabelCacheKey{view.metadataResidency, ws}
			known, ok := knownColdPublication(key)
			if !ok {
				t.Fatal("missing private directory")
			}
			defer known.source.Release()
			installed, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer installed.Release()
			policy, applied, ok := view.residentStamp(ws)
			ordered := metadataStampPrecedes(policy, known.state.stamp)
			if priorInstall {
				ordered = policy == known.state.stamp
			}
			if !ok || known.buildOnly == priorInstall || known.source == installed || !ordered ||
				!installed.behind.Load() || installed.Stamp().revision >= 0 {
				t.Fatalf("expected a historical directory and a partial local winner, policy=%+v prefix=%+v local=%+v", policy, known.state.stamp, installed.Stamp())
			}
			if strings.HasPrefix(mode, "unknown-") {
				// A partial installation replaced the policy alongside the
				// winning logical image, invalidating its public revision.
				policy = installed.Stamp()
				applied = 0
				if mode == "unknown-workspace" {
					policy.workspaceID = "replaced"
				}
				if mode == "unknown-head" {
					applied = known.state.journal.head
				}
				r := view.metadataResidency
				r.mu.Lock()
				r.stamps[ws], r.applied[ws] = policy, applied
				r.mu.Unlock()
			}
			if mode == "save" || mode == "unknown-save" {
				before := view.MetadataWorkUsedForTesting()
				if priorInstall {
					receipt := installed.committedStamp()
					if !metadataStampPrecedes(known.state.stamp, receipt) {
						t.Fatal("missing newer commit receipt")
					}
					older := receipt
					older.revision--
					if view.documentPrivatePolicyMatches(ctx, ws, known, policy, older) {
						t.Fatal("accepted receipt beyond the SQL snapshot")
					}
					pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: view.db, workspace: ws})
					if got := view.documentSummarySource(pinned, ws, id); got != nil {
						got.Release()
						t.Fatal("accepted an already pinned read")
					}
				}
				work := view.metadataResidency.work
				limit := work.limit
				work.limit = 1
				accepted := view.documentPrivatePolicyMatches(ctx, ws, known, policy, installed.committedStamp())
				work.limit = limit
				if accepted || view.MetadataWorkUsedForTesting() != before {
					t.Fatal("policy work shortage was ignored or leaked")
				}
				view.mu.Lock()
				accepted = view.documentPrivatePolicyMatches(ctx, ws, known, policy, installed.committedStamp())
				view.mu.Unlock()
				if accepted || view.MetadataWorkUsedForTesting() != before {
					t.Fatal("busy policy lock was ignored or leaked")
				}
			}
			switch mode {
			case "policy", "unknown-policy":
				view.mu.Lock()
				data := view.workspaces[ws]
				data.ViewerRole = "mismatch"
				view.workspaces[ws] = data
				view.mu.Unlock()
			case "epoch", "unknown-epoch":
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", id); err != nil {
					t.Fatal(err)
				}
			case "pruned", "unknown-pruned":
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", id); err != nil {
					t.Fatal(err)
				}
			}
			want := mode == "save" || mode == "expired" || mode == "unknown-save" || mode == "unknown-expired"
			before := view.MetadataWorkUsedForTesting()
			probe, trace := newMutationTrace(ctx, time.Now())
			source := view.documentSummarySource(probe, ws, id)
			if source != nil {
				stamp, err := readMetadataStamp(ctx, f.db, ws)
				if err != nil || source == installed || source == known.source || source.Stamp() != stamp ||
					!metadataStampPrecedes(known.state.stamp, stamp) || source.fenceState.Load() != nil || source.projectBoundary.Load() != nil {
					t.Fatal("invalid private edit image", err)
				}
				source.Release()
			}
			if (source != nil) != want || view.MetadataWorkUsedForTesting() != before {
				t.Fatalf("accepted=%t want=%t trace=%v", source != nil, want, trace.attrs)
			}
			current, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			current.Release()
			if stamp, head, ok := view.residentStamp(ws); !ok || stamp != policy || head != applied || current != installed {
				t.Fatal("private read changed the resident image or policy")
			}
			if !want {
				return
			}
			const ref = "ci-doc-0"
			var reload WorkspaceReloadTrace
			write := WithWorkspaceReloadTrace(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), &reload)
			write = WithMetadataOutputOwner(write, func(close func()) bool { t.Cleanup(close); return true })
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: token}}
			out := &residentWriteOutcome{}
			calls := 0
			handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
				calls++
				if len(data.Documents) != 1 || data.Documents[0].ID != ref {
					t.Fatal("wrong target")
				}
				data.Documents[0].Title = "after peer race"
				return ref, nil
			}, false, out)
			var events int
			if e := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", id, ref).Scan(&events); e != nil {
				t.Fatal(e)
			}
			if !handled || calls != 1 || reload.FullAttempts != 0 || reload.DeltaAttempts != 0 {
				t.Fatalf("handled=%t calls=%d reload=%+v err=%v", handled, calls, reload, err)
			}
			if mode == "expired" || mode == "unknown-expired" {
				if !errors.Is(err, ErrAuthExpired) || out.written || events != 0 {
					t.Fatalf("expired session: written=%t events=%d err=%v", out.written, events, err)
				}
				return
			}
			if err != nil || !out.written || events != 1 {
				t.Fatalf("written=%t events=%d err=%v", out.written, events, err)
			}
			fresh := coldIncrementalReloadedView(t, f, ws)
			got := documentSaveInstalledProject(t, view, ws, summaryProjectID)
			if got.Summary != "winner" || !reflect.DeepEqual(got, documentSaveInstalledProject(t, fresh, ws, summaryProjectID)) {
				t.Fatal("lost a concurrent project update")
			}
		})
	}
}

// Even a private directory exactly matching SQL cannot be lent directly.
// Exercise the same-stamp branch independently of an installation race.
func TestDocumentSavePrivateSourceSameStamp(t *testing.T) {
	f, _, view, ws := completeProjectInsertFixture(t)
	key := coldLabelCacheKey{view.metadataResidency, ws}
	known, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("missing directory")
	}
	defer known.source.Release()
	private := known
	private.buildOnly = true
	coldPublishKnownMu.Lock()
	coldPublishKnownStates[key] = private
	coldPublishKnownMu.Unlock()
	defer func() {
		coldPublishKnownMu.Lock()
		coldPublishKnownStates[key] = known
		coldPublishKnownMu.Unlock()
	}()
	ctx, trace := newMutationTrace(t.Context(), time.Now())
	if got := view.documentSummarySource(ctx, ws, f.data.Workspace.ID); got != nil {
		got.Release()
		t.Fatal("lent the private base")
	}
	if !reflect.DeepEqual(trace.attrs, []any{"save_source_skip", "revision-window"}) {
		t.Fatalf("unexpected refusal: %v", trace.attrs)
	}
}
