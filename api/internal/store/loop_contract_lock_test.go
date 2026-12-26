package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Enter through the background writer's public dispatch. A private
// withColdMutation would miss the legacy facade's lock and unlock hooks.
func TestLoopContractBehindPeerReloadsOffLock(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	const loopID = "ci-loop-0"
	const eventType = "loop.output_contract"
	const peerName = "Peer before contract"
	err := peer.MutateWorkspace(WithColdWork(t.Context(), "peer fixture"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = peerName
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if installed, _, ok := view.residentStamp(workspace); !ok || installed == stamp {
		t.Fatal("fixture must start with a lagging replica")
	}

	images := func() int64 { return coldDecodeImageBuilds.Load() + coldDecodeImageHits.Load() }
	var coordinated bool
	var startImages, coordinatedImages int64
	var callbacks, scans, coordinatedScans, lockedScans, laterScans int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
		if key != workspace {
			t.Fatalf("coordinated workspace %q, want %q", key, workspace)
		}
		coordinated = true
		startImages = images()
		defer func() { coordinated = false }()
		return apply()
	}))
	ctx := WithColdWork(t.Context(), "loop-output-contract")
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
			return
		}
		// The legacy facade also publishes after commit. Isolate catch-up
		// from that second scan, which cannot be retried as a new write.
		if callbacks != 0 {
			laterScans++
			return
		}
		scans++
		if coordinated {
			coordinatedScans++
		}
		if view.writeMu.TryLock() {
			view.writeMu.Unlock()
		} else {
			lockedScans++
		}
	})
	err = view.MutateWorkspace(ctx, workspace, eventType, loopID, nil, func(data *domain.Bootstrap) error {
		callbacks++
		if coordinated {
			coordinatedImages += images() - startImages
		}
		if len(data.Loops) != 1 || data.Loops[0].ID != loopID || len(data.LoopVersions) != 1 || data.LoopVersions[0].LoopID != loopID {
			t.Fatal("expected only the target loop and its version")
		}
		contract := &domain.LoopOutputContract{Source: "model", InstructionsHash: "ci-hash", Outputs: []domain.LoopContractOutput{}}
		data.Loops[0].OutputContract = contract
		data.LoopVersions[0].OutputContract = contract
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var events int
	if err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?",
		peer.data.Workspace.ID, eventType, loopID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if callbacks != 1 || events != 1 {
		t.Fatalf("callbacks=%d events=%d, want one of each", callbacks, events)
	}
	got := coldIncrementalAssertExact(t, peer, view, workspace, "loop contract after peer")
	if !slices.ContainsFunc(got.APIKeys, func(k domain.APIKey) bool { return k.Name == peerName }) ||
		!slices.ContainsFunc(got.Loops, func(l domain.Loop) bool {
			return l.ID == loopID && l.OutputContract != nil && l.OutputContract.InstructionsHash == "ci-hash"
		}) ||
		!slices.ContainsFunc(got.LoopVersions, func(v domain.LoopVersion) bool {
			return v.LoopID == loopID && v.OutputContract != nil && v.OutputContract.InstructionsHash == "ci-hash"
		}) {
		t.Fatal("missing peer edit, loop contract or version contract")
	}
	t.Logf("before callback: scans=%d coordinated=%d writeMu=%d coordinatedImages=%d; after callback: scans=%d",
		scans, coordinatedScans, lockedScans, coordinatedImages, laterScans)
	if scans != 1 || coordinatedScans != 0 || lockedScans != 0 || coordinatedImages != 0 || laterScans != 0 {
		t.Fatal("want one off-lock catch-up and no publication scan")
	}
}

// The preflight is a hint: the coordinator can admit a writer after a peer
// has already edited the loop, changed its instructions and added a version.
func TestLoopContractRechecksAfterCoordination(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	const loopID = "ci-loop-0"
	ctx := WithColdWork(t.Context(), "loop-output-contract")
	var locks, callbacks, webhooks, realtime int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		if locks == 1 {
			err := peer.MutateWorkspace(ctx, workspace, "loop.updated", loopID, nil, func(data *domain.Bootstrap) error {
				for i := range data.Loops {
					if data.Loops[i].ID == loopID {
						data.Loops[i].Instructions = "peer instructions"
						data.Loops[i].OutputContract = &domain.LoopOutputContract{Source: "person"}
					}
				}
				data.LoopVersions = append(data.LoopVersions, domain.LoopVersion{ID: loopID + "-v2", LoopID: loopID, Version: 2})
				return nil
			})
			if err != nil {
				return err
			}
		}
		return apply()
	}))
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		webhooks++
		if event.Type != "loop.output_contract" || event.AggregateID != loopID {
			t.Errorf("unexpected webhook %q %q", event.Type, event.AggregateID)
		}
	})
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		realtime++
		source, err := view.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		data, err := source.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "loops", ID: loopID}}}, 2<<20)
		if err != nil || len(data.Loops) != 1 || data.Loops[0].SuggestedOutputContract == nil {
			t.Fatal("sink ran before the loop was installed", err)
		}
	})
	err := view.MutateWorkspace(ctx, workspace, "loop.output_contract", loopID, nil, func(data *domain.Bootstrap) error {
		callbacks++
		if !view.writeMu.TryLock() {
			t.Fatal("contract callback holds the parent lock")
		}
		view.writeMu.Unlock()
		if len(data.Loops) != 1 || len(data.LoopVersions) != 2 || data.Loops[0].Instructions != "peer instructions" ||
			data.Loops[0].OutputContract == nil || data.Loops[0].OutputContract.Source != "person" {
			t.Fatal("callback missed the intervening edit")
		}
		data.Loops[0].SuggestedOutputContract = &domain.LoopOutputContract{Source: "model"}
		return nil
	})
	if err != nil || locks != 2 || callbacks != 1 || webhooks != 1 || realtime != 1 {
		t.Fatalf("err=%v locks=%d callbacks=%d webhooks=%d realtime=%d", err, locks, callbacks, webhooks, realtime)
	}
	coldIncrementalAssertExact(t, peer, view, workspace, "loop contract coordination race")
}

func TestLoopContractAllMatchingVersions(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	const loopID = "ci-loop-0"
	ctx := WithColdWork(t.Context(), "loop-output-contract")
	err := peer.MutateWorkspace(ctx, workspace, "loop.updated", loopID, nil, func(data *domain.Bootstrap) error {
		for i := 2; i <= 50; i++ {
			data.LoopVersions = append(data.LoopVersions, domain.LoopVersion{ID: fmt.Sprintf("%s-v%d", loopID, i), LoopID: loopID, Version: i,
				Definition: domain.LoopDefinition{Instructions: strings.Repeat("x", 6<<10)}})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 11, 13, 12, 0, 0, 0, time.FixedZone("", 345*60))
	var events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	for range 2 {
		err := view.MutateWorkspace(ctx, workspace, "loop.output_contract", loopID, nil, func(data *domain.Bootstrap) error {
			if len(data.Loops) != 1 || len(data.LoopVersions) != 50 {
				t.Fatal("missing version history")
			}
			contract := &domain.LoopOutputContract{Source: "model", InstructionsHash: "match", ExtractedAt: &stamp}
			data.Loops[0].OutputContract = contract
			for i := range data.LoopVersions {
				data.LoopVersions[i].OutputContract = contract
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	got := coldIncrementalAssertExact(t, peer, view, workspace, "loop contract full history")
	var changed int
	for _, v := range got.LoopVersions {
		if v.LoopID == loopID && v.OutputContract != nil && v.OutputContract.InstructionsHash == "match" {
			changed++
		}
	}
	if events != 1 || changed != 50 {
		t.Fatalf("events=%d updated versions=%d", events, changed)
	}
}

func TestLoopContractRejectsCommit(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	ctx := WithColdWork(t.Context(), "loop-output-contract")
	original, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Release()
	rejected := errors.New("reject contract commit")
	hooks := peer.db.commitHooks.Load()
	peer.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[workspace] != nil {
			tx.writeErr = rejected
		}
	}})
	defer peer.db.commitHooks.Store(hooks)
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { t.Error("published a rejected contract") })
	err = view.MutateWorkspace(ctx, workspace, "loop.output_contract", "ci-loop-0", nil, func(data *domain.Bootstrap) error {
		data.Loops[0].OutputContract = &domain.LoopOutputContract{Source: "model"}
		return nil
	})
	if !errors.Is(err, rejected) {
		t.Fatalf("commit error %v", err)
	}
	peer.db.commitHooks.Store(hooks)
	current, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if current != original || len(view.metadataResidency.coldSlot) != 0 || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("rejected contract replaced the source or retained work")
	}
	coldIncrementalAssertExact(t, peer, view, workspace, "rejected loop contract")
}

func TestLoopContractRecoversMissingPublication(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, peer, ws, 1)
	forgetColdPublications(view.metadataResidency, ws)

	const loopID = "ci-loop-0"
	ctx := WithColdWork(t.Context(), "loop-output-contract")
	err := view.MutateWorkspace(ctx, ws, "loop.output_contract", loopID, nil, func(data *domain.Bootstrap) error {
		if len(data.Loops) != 1 || data.Loops[0].ID != loopID || len(data.LoopVersions) != 1 {
			t.Fatal("expected the target loop and its version")
		}
		contract := &domain.LoopOutputContract{Source: "model", InstructionsHash: "ci-hash", Outputs: []domain.LoopContractOutput{}}
		data.Loops[0].OutputContract = contract
		data.LoopVersions[0].OutputContract = contract
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := coldIncrementalAssertExact(t, peer, view, ws, "loop contract after full recovery")
	if !slices.ContainsFunc(got.Loops, func(loop domain.Loop) bool {
		return loop.ID == loopID && loop.OutputContract != nil && loop.OutputContract.InstructionsHash == "ci-hash"
	}) {
		t.Fatal("missing stored loop contract")
	}
}

func TestLoopContractRecoveryRace(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, peer, ws, 1)
	forgetColdPublications(view.metadataResidency, ws)
	raced := false
	hook := func() {
		if !raced {
			raced = true
			writerPeerChange(t, peer, ws, 2)
		}
	}
	prior := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(prior)
	const id = "ci-loop-0"
	ctx := WithColdWork(t.Context(), "loop-output-contract")
	calls := 0
	err := view.MutateWorkspace(ctx, ws, "loop.output_contract", id, nil, func(data *domain.Bootstrap) error {
		calls++
		contract := &domain.LoopOutputContract{Source: "model", InstructionsHash: "race", Outputs: []domain.LoopContractOutput{}}
		data.Loops[0].OutputContract = contract
		data.LoopVersions[0].OutputContract = contract
		return nil
	})
	if err != nil || !raced || calls != 1 {
		t.Fatalf("raced=%t callbacks=%d err=%v", raced, calls, err)
	}
	var events int
	if err := peer.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='loop.output_contract' AND aggregate_id=?", peer.data.Workspace.ID, id).Scan(&events); err != nil || events != 1 {
		t.Fatalf("events=%d err=%v", events, err)
	}
	got := coldIncrementalAssertExact(t, peer, view, ws, "loop contract after recovery race")
	if !slices.ContainsFunc(got.Loops, func(l domain.Loop) bool {
		return l.ID == id && l.OutputContract != nil && l.OutputContract.InstructionsHash == "race"
	}) ||
		!slices.ContainsFunc(got.LoopVersions, func(v domain.LoopVersion) bool {
			return v.LoopID == id && v.OutputContract != nil && v.OutputContract.InstructionsHash == "race"
		}) {
		t.Fatal("missing loop or version contract")
	}
}
