package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestChatAskRefreshOutsideLocks(t *testing.T) {
	for _, mode := range []string{"current", "delta", "no-base", "cancel", "coordinator-race", "continuous-race", "callback-stale", "callback-retry", "timestamp"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ws, actor := f.data.Workspace.URLKey, f.data.Viewer
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			base := ContextWithActor(t.Context(), actor)
			input := ChatRequestAskInput{ID: idgen.New("ask_"), IssueID: idgen.New("issue_"), Source: "lark"}
			clock := time.Now().UTC()
			advance := func() {
				t.Helper()
				other := input
				other.ID = idgen.New("ask_")
				if mode != "coordinator-race" {
					other.IssueID = idgen.New("issue_")
				}
				if err := peer.CreateChatRequestAsk(base, ws, other, askCallback(other, actor, clock)); err != nil {
					t.Fatal("peer", err)
				}
			}
			switch mode {
			case "delta", "no-base", "cancel", "timestamp":
				advance()
			}
			if mode == "no-base" || mode == "current" || mode == "cancel" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			var inputs *MetadataTimestampInputs
			if mode == "timestamp" {
				ctx, inputs = view.WithMetadataTimestampInputs(ctx)
			}
			var trace WorkspaceReloadTrace
			var coordinated bool
			var scans, locks, calls int
			ctx = WithSQLStatementObserver(WithWorkspaceReloadTrace(ctx, &trace), func(q string) {
				if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if !view.writeMu.TryLock() {
					t.Error("directory scanned under local write lock")
				} else {
					view.writeMu.Unlock()
				}
				if coordinated {
					t.Error("directory scanned under coordinator")
				}
				if mode == "cancel" {
					cancel()
				}
			})
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
				locks++
				if key != ws {
					t.Fatal("wrong workspace")
				}
				if mode == "continuous-race" || mode == "coordinator-race" && locks == 1 {
					advance()
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			}))
			callback := askCallback(input, actor, clock)
			err := view.CreateChatRequestAsk(ctx, ws, input, func(data *domain.Bootstrap) (string, error) {
				calls++
				if !coordinated || data.Workspace.ID != f.data.Workspace.ID || (len(data.Asks) != 0) != (mode == "coordinator-race") {
					t.Fatal("wrong callback source or coordinator")
				}
				if inputs != nil {
					if _, err := inputs.ParseRFC3339("2026-12-11T12:00:00Z"); err != nil {
						t.Fatal("unbound parser", err)
					}
				}
				if mode == "callback-stale" {
					return "", errMutationCopyStale
				}
				if mode == "callback-retry" && calls == 1 {
					return "", ErrConcurrentWrite
				}
				return callback(data)
			})
			wantCalls, wantLocks, wantWrites := 1, 1, 1
			var wantErr error
			switch mode {
			case "cancel":
				wantCalls, wantLocks, wantWrites, wantErr = 0, 0, 0, context.Canceled
			case "continuous-race":
				wantCalls, wantLocks, wantWrites, wantErr = 0, fullMutationAttempts, 0, errMutationCopyStale
			case "coordinator-race":
				wantLocks, wantWrites = 2, 0
			case "callback-stale":
				wantWrites, wantErr = 0, errMutationCopyStale
			case "callback-retry":
				wantLocks, wantCalls = 2, 2
			}
			if !errors.Is(err, wantErr) || locks != wantLocks || calls != wantCalls || trace.LockedReload != 0 || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatalf("err=%v locks=%d calls=%d used=%d trace=%+v", err, locks, calls, view.MetadataWorkUsedForTesting(), trace)
			}
			switch mode {
			case "no-base":
				if scans == 0 || trace.FullAttempts != 1 {
					t.Fatal("missing full recovery", trace)
				}
			case "delta", "coordinator-race", "timestamp":
				if scans == 0 || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
					t.Fatal("missing incremental recovery", trace)
				}
			case "current":
				if scans != 0 {
					t.Fatal("exact source unexpectedly rebuilt")
				}
			}
			if inputs != nil {
				if _, err := inputs.ParseRFC3339("2026-12-11T12:00:00Z"); !errors.Is(err, ErrMetadataRecordQuery) {
					t.Fatal("retained parser", err)
				}
			}
			if events, err := f.Events(t.Context(), input.ID); err != nil || len(events) != wantWrites {
				t.Fatal("event count", len(events), err)
			}
			if audit, err := f.ListAuditEntries(t.Context(), f.data.Workspace.ID, AuditQuery{ResourceID: input.ID}); err != nil || len(audit) != wantWrites {
				t.Fatal("audit count", len(audit), err)
			}
		})
	}
}

func TestChatAskStandaloneAfterMissedInstall(t *testing.T) {
	f, view, ws, ctx := attachmentFenceFixture(t)
	clock := time.Now().UTC()
	create := func(input ChatRequestAskInput) {
		t.Helper()
		if err := view.CreateChatRequestAsk(ctx, ws, input, askCallback(input, f.data.Viewer, clock)); err != nil {
			t.Fatal(err)
		}
	}
	// Start with a record-backed collection.
	create(ChatRequestAskInput{ID: idgen.New("ask_"), IssueID: idgen.New("issue_"), Source: "chat"})
	view = coldIncrementalReloadedView(t, f, ws)
	input := ChatRequestAskInput{ID: idgen.New("ask_"), IssueID: idgen.New("issue_"), Source: "chat"}
	overlap := false
	prior := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		if overlap || tx.metadataCommitStamps[ws] == nil {
			return
		}
		overlap = true
		if err := view.AppendDocumentAttachment(ctx, ws, fencedAttachmentID, "local", func(data *domain.Bootstrap) error {
			return appendFencedFile(t, data, "local")
		}); err != nil {
			t.Fatal(err)
		}
	}})
	defer f.db.commitHooks.Store(prior)
	create(input)
	f.db.commitHooks.Store(prior)
	if !overlap || view.coordinator != nil || !view.WorkspaceUnpublished(ws) || !view.installedBehind(ws) {
		t.Fatal("expected a standalone copy awaiting refresh")
	}
	retry := input
	retry.ID = idgen.New("ask_")
	create(retry)
	create(input)
	for id, want := range map[string]int{input.ID: 1, retry.ID: 0} {
		if events, err := f.Events(t.Context(), id); err != nil || len(events) != want {
			t.Errorf("events=%d want=%d err=%v", len(events), want, err)
		}
		if audit, err := f.ListAuditEntries(t.Context(), f.data.Workspace.ID, AuditQuery{ResourceID: id}); err != nil || len(audit) != want {
			t.Errorf("audit=%d want=%d err=%v", len(audit), want, err)
		}
	}
	var matches int
	for _, ask := range storedState(t, f.SQLiteStore, ws).Asks {
		if ask.IssueID == input.IssueID {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("stored %d Asks for one issue", matches)
	}
}
