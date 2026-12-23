package store

import (
	"context"
	"database/sql"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/coordination"
)

// Counters for one load rig measurement, not to be merged: who keeps database
// transactions open, for how long, and how much of that time a statement ran.
// Nothing here changes when a transaction begins or ends.

// Tx is the driver transaction of a sqlTx. It has this name because sqlTx
// embeds it: every use of the inner transaction then goes through it too.
type Tx struct {
	*sql.Tx
	name       string
	read       bool
	slot       *writeSlot
	begin      time.Duration // the round trip that opened it
	began      time.Time
	first      atomic.Int64 // when the first statement started, after began
	statements atomic.Int64
	sql        atomic.Int64 // until a statement returned its first rows
	end        atomic.Int64 // COMMIT or ROLLBACK
	once       sync.Once
	// The marked parts of a request's snapshot, used by its goroutine only.
	request                                          int64
	common, extra, commonStatements, extraStatements int64
}

var openReads, openWrites atomic.Int64

// openTxLongest holds the longest time open per name since the start.
var openTxLongest sync.Map // name -> *atomic.Int64

func countTx(ctx context.Context, tx *sql.Tx, options *sql.TxOptions, slot *writeSlot, begin time.Duration) *Tx {
	counted := &Tx{Tx: tx, slot: slot, begin: begin, request: openRequest(ctx), read: options != nil && options.ReadOnly, began: time.Now()}
	mode, open := "write", &openWrites
	if counted.read {
		mode, open = "read", &openReads
	}
	open.Add(1)
	counted.name = mode + "|" + coordination.Route(ctx) + "|" + openTxCaller()
	return counted
}

func (tx *Tx) statement() func() {
	start := time.Now()
	tx.statements.Add(1)
	tx.first.CompareAndSwap(0, max(int64(start.Sub(tx.began)), 1))
	return func() { tx.sql.Add(int64(time.Since(start))) }
}

func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	defer tx.statement()()
	return tx.Tx.ExecContext(ctx, query, args...)
}

func (tx *Tx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	defer tx.statement()()
	return tx.Tx.QueryContext(ctx, query, args...)
}

func (tx *Tx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	defer tx.statement()()
	return tx.Tx.QueryRowContext(ctx, query, args...)
}

func (tx *Tx) Commit() error {
	defer tx.ended(time.Now())
	return tx.Tx.Commit()
}

func (tx *Tx) Rollback() error {
	defer tx.ended(time.Now())
	return tx.Tx.Rollback()
}

// ended counts the transaction at its first COMMIT or ROLLBACK.
func (tx *Tx) ended(start time.Time) {
	tx.once.Do(func() {
		now := time.Now()
		open, end := int64(now.Sub(tx.began)), int64(now.Sub(start))
		kind := byte('w')
		if tx.read {
			kind = 'r'
			openReads.Add(-1)
		} else {
			openWrites.Add(-1)
		}
		name := "openTx|" + tx.name
		countSave(name+"|count", 1)
		countSave(name+"|open", open)
		countSave(name+"|sql", tx.sql.Load())
		countSave(name+"|end", end)
		countSave(name+"|statements", tx.statements.Load())
		if first := tx.first.Load(); first > 0 {
			countSave(name+"|sinceFirst", open-first)
		}
		noteLongest(tx.name, open)
		logOpen(tx.name, openLogEntry{kind: kind, request: tx.request, start: tx.began.UnixNano(), end: open, first: tx.first.Load(), common: tx.common, extra: tx.extra,
			sql: tx.sql.Load(), statements: int32(tx.statements.Load()), commonStatements: int32(tx.commonStatements), extraStatements: int32(tx.extraStatements)})
		if tx.slot != nil {
			hold := tx.slot.kind + ".hold"
			countSave(hold+".begin", int64(tx.begin))
			countSave(hold+".sql", tx.sql.Load())
			countSave(hold+".end", end)
			countSave(hold+".statements", tx.statements.Load())
		}
	})
}

func noteLongest(name string, open int64) {
	value, ok := openTxLongest.Load(name)
	if !ok {
		value, _ = openTxLongest.LoadOrStore(name, new(atomic.Int64))
	}
	longest := value.(*atomic.Int64)
	for old := longest.Load(); open > old && !longest.CompareAndSwap(old, open); old = longest.Load() {
	}
}

// countSingleRead counts a statement outside a transaction. MySQL shows it as
// an open read-only transaction while it runs.
func countSingleRead(ctx context.Context) func() {
	start := time.Now()
	return func() {
		route, took := coordination.Route(ctx), int64(time.Since(start))
		name := "openTx|single|" + route + "|"
		countSave(name+"|count", 1)
		countSave(name+"|open", took)
		logOpen("single|"+route, openLogEntry{kind: 's', request: openRequest(ctx), start: start.UnixNano(), end: took})
	}
}

// OpenTransactionsNow returns the transactions open now and, per name, the
// longest one since the start.
func OpenTransactionsNow() map[string]int64 {
	out := map[string]int64{"now.openTx.read": openReads.Load(), "now.openTx.write": openWrites.Load()}
	openTxLongest.Range(func(name, longest any) bool {
		out["now.openTx.longest|"+name.(string)] = longest.(*atomic.Int64).Load()
		return true
	})
	return out
}

var openTxCallers sync.Map // [12]uintptr -> string

// openTxCaller names the four functions that led to BEGIN, innermost first.
func openTxCaller() string {
	var pcs [12]uintptr
	runtime.Callers(3, pcs[:])
	if name, ok := openTxCallers.Load(pcs); ok {
		return name.(string)
	}
	names := []string{}
	for frames, more := runtime.CallersFrames(pcs[:]), true; more && len(names) < 4; {
		var frame runtime.Frame
		frame, more = frames.Next()
		name := frame.Function[strings.LastIndexByte(frame.Function, '/')+1:]
		if name == "" || strings.HasPrefix(name, "runtime.") || strings.HasPrefix(name, "store.(*sqlDatabase).") {
			continue
		}
		name = strings.NewReplacer("store.(*SQLiteStore).", "", "store.", "", "main.(*server).", "", "(*", "", ")", "").Replace(name)
		names = append(names, name)
	}
	name := strings.Join(names, "<")
	openTxCallers.Store(pcs, name)
	return name
}
