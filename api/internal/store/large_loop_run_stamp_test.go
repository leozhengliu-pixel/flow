package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Keep the server's start read open while stamping loops at the transaction
// size limits, including a v1 append and a peer commit after the read.

// peak samples the admitted metadata work of store until stop.
type largeLoopRunStampPeak struct {
	mu   sync.Mutex
	peak int
	done chan struct{}
	wait sync.WaitGroup
}

func watch(source *SQLiteStore) *largeLoopRunStampPeak {
	p := &largeLoopRunStampPeak{done: make(chan struct{})}
	p.wait.Add(1)
	go func() {
		defer p.wait.Done()
		ticker := time.NewTicker(200 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-p.done:
				return
			case <-ticker.C:
				p.sample(source)
			}
		}
	}()
	return p
}

func (p *largeLoopRunStampPeak) sample(source *SQLiteStore) {
	used := source.MetadataWorkUsedForTesting()
	p.mu.Lock()
	p.peak = max(p.peak, used)
	p.mu.Unlock()
}

func (p *largeLoopRunStampPeak) stop() int {
	select {
	case <-p.done:
	default:
		close(p.done)
	}
	p.wait.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peak
}

// peerLoop commits edit to the canonical loop row directly,
// as a writer in another process would, after both copies were installed.
func largeLoopRunStampPeerLoop(t *testing.T, f scaleFixture, workspace, id string, edit func(*domain.Loop)) {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var raw []byte
	if err := tx.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='loops' AND record_key=?`, workspace, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var loop domain.Loop
	if err := json.Unmarshal(raw, &loop); err != nil {
		t.Fatal(err)
	}
	edit(&loop)
	largeRowWritePut(t, tx, workspace, "loops", id, loop, largeRowWriteOrder(t, tx, workspace, "loops", id))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestLargeLoopRunStampGolden(t *testing.T) {
	largeLoopRunStamps(t, 0, false, true)
}

func TestLargeLoopRunStampGoldenPart2(t *testing.T) {
	largeLoopRunStamps(t, 1, false)
}

func TestLargeLoopRunStampGoldenPart2Reloaded(t *testing.T) {
	largeLoopRunStamps(t, 1, true)
}

func TestLargeLoopRunStampGoldenPart3(t *testing.T) {
	largeLoopRunStamps(t, 2, false, true)
}

func TestLargeLoopRunStampGoldenPart4(t *testing.T) {
	// Normalizing the 15 MiB row needs more than the default read share.
	t.Setenv("FLOW_METADATA_WORK_BYTES", strconv.Itoa(320<<20))
	largeLoopRunStamps(t, 3, false, true)
}

func largeLoopRunStamps(t *testing.T, part int, reloads ...bool) {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	if f.db.maxTransactionBytes != largeRowWriteTx {
		t.Fatal("SW420 sizes assume the production transaction budget", f.db.maxTransactionBytes)
	}
	workspace := f.data.Workspace.URLKey
	prefix := idgen.New("sw420-")
	target, other := prefix+"target", prefix+"other"
	at := time.Date(2026, 11, 16, 1, 2, 3, 0, time.UTC)
	now := time.Date(2026, 11, 17, 4, 5, 6, 7, time.UTC)
	peerAt := now.Add(-time.Hour)
	// The transaction limits for this body: a stamp that also
	// writes the v1 snapshot fits at 11 MiB and is refused at 13 MiB; a
	// stamp of a loop that already has a version fits at 15 MiB.
	stampMax, stampOver, touchMax := 11<<20, 13<<20, 15<<20
	base := func(id string) domain.Loop {
		return domain.Loop{ID: id, Name: "Loop " + id, Status: "published", Enabled: true, TriggerType: "schedule", Level: "workspace",
			TriggerConfig: map[string]any{"unit": "day", "interval": 1}, Instructions: "Reply.", Creator: f.data.Viewer,
			InstructionsData: map[string]any{"type": "doc", "native": int64(9007199254740993)}, ConnectorIDs: []string{"c"},
			Description: "Small description", CreatedAt: at, UpdatedAt: at, PublishedAt: &at}
	}
	instructions := func(size int) func(*domain.Bootstrap) {
		return func(data *domain.Bootstrap) {
			data.Loops[1].Instructions = largeRowWriteBody("legal large loop instructions", size)
		}
	}
	otherVersion := func(seed func(*domain.Bootstrap)) func(*domain.Bootstrap) {
		return func(data *domain.Bootstrap) {
			seed(data)
			data.LoopVersions = []domain.LoopVersion{{ID: other + "_v1", LoopID: other, Version: 1, PublishedAt: at,
				Definition: domain.LoopDefinition{Name: "Other", Instructions: "Other body."}}}
		}
	}
	ownVersion := func(seed func(*domain.Bootstrap)) func(*domain.Bootstrap) {
		return func(data *domain.Bootstrap) {
			seed(data)
			data.LoopVersions = []domain.LoopVersion{{ID: target + "_v3", LoopID: target, Version: 3, PublishedAt: at,
				Definition: domain.LoopDefinition{Name: "Old", Instructions: "Old body."}}}
			data.Loops[1].Version, data.Loops[1].VersionID = 3, target+"_v3"
		}
	}
	cases := []struct {
		name    string
		seed    func(*domain.Bootstrap)
		peer    func(*domain.Loop)
		want    string
		refused bool
	}{
		{name: "first-version-7mib", seed: instructions(7 << 20), want: target + "_v1"},
		{name: "first-version-at-max", seed: instructions(stampMax), want: target + "_v1"},
		{name: "appended-v1-at-max", seed: otherVersion(instructions(stampMax)), want: target + "_v1"},
		{name: "existing-version-at-max", seed: ownVersion(instructions(touchMax)), want: target + "_v3"},
		{name: "first-version-over", seed: instructions(stampOver), refused: true},
		{name: "appended-v1-over", seed: otherVersion(instructions(stampOver)), refused: true},
		{name: "peer-renamed", seed: instructions(4 << 20), want: target + "_v1",
			peer: func(loop *domain.Loop) { loop.Name = "Peer renamed loop" }},
		{name: "peer-stamped-conflict", seed: instructions(4 << 20), want: target + "_v1",
			peer: func(loop *domain.Loop) { loop.LastRunAt = &peerAt }},
		{name: "peer-instructions-conflict", seed: otherVersion(instructions(4 << 20)), want: target + "_v1",
			peer: func(loop *domain.Loop) {
				loop.Instructions = largeRowWriteBody("peer replaced instructions", 4<<20)
			}},
		{name: "peer-existing-version-stamped", seed: ownVersion(instructions(6 << 20)), want: target + "_v3",
			peer: func(loop *domain.Loop) { loop.LastRunAt = &peerAt }},
	}
	reset := func(seed func(*domain.Bootstrap)) {
		t.Helper()
		data := f.data
		data.Loops = []domain.Loop{base(other), base(target)}
		data.LoopVersions = nil
		if seed != nil {
			seed(&data)
		}
		largeRowWriteSeed(t, f, data)
	}
	for index, spec := range cases {
		if index%4 != part {
			continue
		}
		for _, reload := range reloads {
			t.Run(fmt.Sprintf("%s/reload=%t", spec.name, reload), func(t *testing.T) {
				reset(spec.seed)
				if reload && spec.name == "existing-version-at-max" {
					t.Run("default-work-budget", func(t *testing.T) {
						t.Setenv("FLOW_METADATA_WORK_BYTES", strconv.Itoa(metadataWorkBytesDefault))
						opened, err := OpenDatabaseContext(t.Context(), config)
						if opened != nil {
							_ = opened.Close()
						}
						if opened != nil || !errors.Is(err, ErrMetadataWorkBudget) {
							t.Fatalf("startup with the default work budget: %v", err)
						}
					})
				}
				source := f.SQLiteStore
				if reload {
					var err error
					source, err = OpenDatabaseContext(t.Context(), config)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = source.Close() })
				} else if err := source.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				peak := watch(source)
				defer peak.stop()
				decodes := source.WorkspaceMetadataDecodes()
				read, found, err := source.BeginLoopRunStartRead(t.Context(), workspace, target)
				if err != nil || !found || len(read.Data.Loops) != 1 {
					t.Fatal("start read failed", found, err)
				}
				defer read.Close()
				captured := read.Data.Loops[0]
				ctx, err := read.MutationContext(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if spec.peer != nil {
					largeLoopRunStampPeerLoop(t, f, workspace, target, spec.peer)
				}
				prior := captureLoopStampState(t, f, workspace)
				journal := loopStampJournal(t, source, f.data.Workspace.ID, "")
				var hooks []domain.DomainEvent
				var live []domain.RealtimeEvent
				source.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
				source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { live = append(live, event) })
				var version domain.LoopVersion
				attempts := 0
				stamp := loopRunStartStamp(target, now, &version, func(*domain.Bootstrap) {
					attempts++
					peak.sample(source)
				})
				ctx = WithSQLStatementObserver(ctx, func(string) { peak.sample(source) })
				err = source.MutateLoopRunStart(ctx, workspace, target, map[string]any{"runId": "run", "trigger": "manual"}, stamp)
				worst := peak.stop()
				source.SetWebhookSink(nil)
				source.SetRealtimeSink(nil)
				read.Close()
				if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != decodes || worst > 176<<20 {
					t.Fatalf("stamp leaked work, decoded the workspace, or exceeded its work limit: peak=%d", worst)
				}
				t.Logf("attempts=%d peak_work=%d", attempts, worst)
				wantAttempts := 1
				if spec.name == "peer-stamped-conflict" || spec.name == "peer-existing-version-stamped" {
					wantAttempts = 2
				}
				if spec.refused && !errors.Is(err, ErrTransactionWriteBudget) || !spec.refused && err != nil || attempts != wantAttempts {
					t.Fatalf("stamp error=%v attempts=%d, want attempts=%d transaction budget refusal=%t", err, attempts, wantAttempts, spec.refused)
				}
				checkLoopStamp(t, f, target, now, prior, journal, hooks, live, version, spec.want, spec.refused, &captured)
			})
		}
	}
}
