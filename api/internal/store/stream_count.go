package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StreamMoved is set when a live event read was refused only because a
// workspace revision moved while it ran. The refusal itself is unchanged.
type StreamMoved struct{ flag atomic.Bool }

func (m *StreamMoved) Take() bool { return m.flag.Swap(false) }

type streamMovedKey struct{}

func WithStreamMoved(ctx context.Context, moved *StreamMoved) context.Context {
	return context.WithValue(ctx, streamMovedKey{}, moved)
}

func NoteStreamMoved(ctx context.Context) {
	if moved, _ := ctx.Value(streamMovedKey{}).(*StreamMoved); moved != nil {
		moved.flag.Store(true)
	}
}

// StreamSQL adds up the statements of one part of the live projection. Wait
// is the time until the statement had a connection.
type StreamSQL struct {
	Main, Critical struct{ Statements, Wait, Nanos atomic.Int64 }
	// Begin includes the round trip that opens the transaction. Blind
	// statements have no argument that could tell when the wait ended.
	Begins, Begin, Tx, Blind atomic.Int64
	// Issue bodies read for a live event or a sync page, one statement each,
	// and those of calls that asked for a single issue.
	IssueReads, IssueSingles atomic.Int64
}

type streamSQLKey struct{}

func WithStreamSQL(ctx context.Context, counts *StreamSQL) context.Context {
	return context.WithValue(ctx, streamSQLKey{}, counts)
}

func streamSQL(ctx context.Context) *StreamSQL {
	counts, _ := ctx.Value(streamSQLKey{}).(*StreamSQL)
	return counts
}

// database/sql reads the arguments only after it has a connection, so the
// first text argument notes that moment. Its value is unchanged.
type streamSQLText struct {
	text  string
	start time.Time
	wait  time.Duration
	seen  bool
}

func (v *streamSQLText) Value() (driver.Value, error) {
	if !v.seen {
		v.seen, v.wait = true, time.Since(v.start)
	}
	return v.text, nil
}

func StreamSQLOf(ctx context.Context) *StreamSQL { return streamSQL(ctx) }

func countIssueRead(ctx context.Context, ids int) {
	counts := streamSQL(ctx)
	if counts == nil {
		countSave("issueReads.other", 1)
		return
	}
	counts.IssueReads.Add(1)
	if ids == 1 {
		counts.IssueSingles.Add(1)
	}
}

func countStreamStatement(ctx context.Context, critical bool, args []any) ([]any, func()) {
	counts := streamSQL(ctx)
	if counts == nil {
		return args, func() {}
	}
	start := time.Now()
	var text *streamSQLText
	for i, arg := range args {
		if value, ok := arg.(string); ok {
			text = &streamSQLText{text: value, start: start}
			args = slices.Clone(args)
			args[i] = text
			break
		}
	}
	return args, func() {
		took := time.Since(start)
		if text == nil {
			counts.Blind.Add(int64(took))
			return
		}
		pool := &counts.Main
		if critical {
			pool = &counts.Critical
		}
		pool.Statements.Add(1)
		pool.Nanos.Add(int64(took))
		if text.seen {
			took = text.wait
		}
		// A statement that never had a connection only waited.
		pool.Wait.Add(int64(took))
	}
}

func countStreamBegin(ctx context.Context) func() {
	counts := streamSQL(ctx)
	if counts == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		counts.Begins.Add(1)
		counts.Begin.Add(int64(time.Since(start)))
	}
}

func countStreamTx(ctx context.Context) func() {
	counts := streamSQL(ctx)
	if counts == nil {
		return func() {}
	}
	start := time.Now()
	return func() { counts.Tx.Add(int64(time.Since(start))) }
}

// IssueSnapshotCounts returns, per route, the snapshot reads that used the
// installed policy copy and those that read the policy from SQL.
func IssueSnapshotCounts() map[string]int64 {
	out := map[string]int64{}
	for name, value := range issueReadSnapshotCounters() {
		out["snapshot."+strings.ReplaceAll(strings.TrimPrefix(name, IssueReadSnapshotCounterPrefix), " ", "_")] = value
	}
	return out
}

// StreamPools adds up the main pools and the critical pools.
func StreamPools() (main, critical sql.DBStats) {
	add := func(total *sql.DBStats, pool *sql.DB) {
		stats := pool.Stats()
		total.WaitCount += stats.WaitCount
		total.WaitDuration += stats.WaitDuration
		total.OpenConnections += stats.OpenConnections
		total.InUse += stats.InUse
		total.MaxOpenConnections += stats.MaxOpenConnections
	}
	databasePools.Range(func(key, _ any) bool {
		d := key.(*sqlDatabase)
		add(&main, d.DB)
		if d.critical != nil {
			add(&critical, d.critical)
		}
		return true
	})
	return main, critical
}

var saveCounts sync.Map // name -> *atomic.Int64

func countSave(name string, n int64) {
	counter, ok := saveCounts.Load(name)
	if !ok {
		counter, _ = saveCounts.LoadOrStore(name, &atomic.Int64{})
	}
	counter.(*atomic.Int64).Add(n)
}

// countSaveStage notes how one step of a save attempt ended and its time.
func countSaveStage(stage string, start time.Time, err error) {
	result := "ok"
	if reason, fallback := residentFallbackReason(err); fallback {
		result = strings.ReplaceAll(reason, " ", "-")
	} else if errors.Is(err, ErrConcurrentWrite) {
		result = "concurrent-write"
	} else if err != nil {
		result = "error"
	}
	countSave(stage+"."+result, 1)
	countSave(stage+".nanos", int64(time.Since(start)))
}

// saveStages follows one transaction of a document save: how long it spent in
// each stage, waiting included, and the stage in which it ended. "finish" is
// the end of the transaction outside its journal, "install" what follows a
// successful COMMIT. All methods accept nil, for every other transaction.
type saveStages struct {
	name  string
	since time.Time
}

func newSaveStages(editor bool) *saveStages {
	if !editor {
		return nil
	}
	countSave("stage.begin.entered", 1)
	return &saveStages{"begin", time.Now()}
}

// enter starts a stage and returns the one it leaves.
func (p *saveStages) enter(name string) string {
	if p == nil {
		return ""
	}
	now, left := time.Now(), p.name
	countSave("stage."+left+".nanos", int64(now.Sub(p.since)))
	countSave("stage."+name+".entered", 1)
	p.name, p.since = name, now
	return left
}

func (p *saveStages) end(err error) {
	if p != nil {
		countSaveStage("stage."+p.name+".ended", p.since, err)
		countSave("stage."+p.name+".nanos", int64(time.Since(p.since)))
	}
}

// SaveCounts returns the document save counters.
func SaveCounts() map[string]int64 {
	out := map[string]int64{}
	saveCounts.Range(func(name, counter any) bool {
		out["save."+name.(string)] = counter.(*atomic.Int64).Load()
		return true
	})
	return out
}
