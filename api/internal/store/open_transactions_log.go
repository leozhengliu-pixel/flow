package store

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// A line per transaction, single statement and request, kept in memory until
// the load rig fetches it. A measurement needs them one by one to tell what
// would have been open at the same time without a part of a request.

const openLogLimit = 400000

type openLogEntry struct {
	kind                                          byte // r read, w write, s single statement, h request
	name                                          int32
	statements, commonStatements, extraStatements int32
	request, start                                int64 // start in nanoseconds since 1970, the others since start
	first, common, extra, sql, end                int64
}

var openLog struct {
	sync.Mutex
	names   map[string]int32
	entries []openLogEntry
	lost    int64
}

func logOpen(name string, entry openLogEntry) {
	openLog.Lock()
	defer openLog.Unlock()
	if len(openLog.entries) >= openLogLimit {
		openLog.lost++
		return
	}
	id, ok := openLog.names[name]
	if !ok {
		if openLog.names == nil {
			openLog.names = map[string]int32{}
		}
		id = int32(len(openLog.names))
		openLog.names[name] = id
	}
	entry.name = id
	openLog.entries = append(openLog.entries, entry)
}

// WriteOpenLog prints the entries that began at or after since, times in
// microseconds.
func WriteOpenLog(w io.Writer, since int64) {
	openLog.Lock()
	entries, lost := openLog.entries, openLog.lost
	names := make([]string, len(openLog.names))
	for name, id := range openLog.names {
		names[id] = name
	}
	openLog.Unlock()
	fmt.Fprintf(w, "lost %d\n", lost)
	for id, name := range names {
		fmt.Fprintf(w, "name %d %s\n", id, name)
	}
	for _, e := range entries {
		if e.start >= since {
			fmt.Fprintf(w, "%c %d %d %d %d %d %d %d %d %d %d %d\n", e.kind, e.name, e.request, (e.start-since)/1e3, e.end/1e3, e.first/1e3, e.common/1e3, e.extra/1e3,
				e.sql/1e3, e.statements, e.commonStatements, e.extraStatements)
		}
	}
}

type openRequestKey struct{}

var openRequests atomic.Int64

// LogRequest numbers a request, so that its transactions can be found.
func LogRequest(ctx context.Context, route string, arrived time.Time) (context.Context, func()) {
	id := openRequests.Add(1)
	return context.WithValue(ctx, openRequestKey{}, id), func() {
		logOpen(route, openLogEntry{kind: 'h', request: id, start: arrived.UnixNano(), end: int64(time.Since(arrived))})
	}
}

func openRequest(ctx context.Context) int64 {
	id, _ := ctx.Value(openRequestKey{}).(int64)
	return id
}

// MarkCommonEnd notes the end of the authorization every route shares. What
// the snapshot does after it belongs to the route.
func (r *IssueReadSnapshot) MarkCommonEnd() {
	if r.tx != nil && r.tx.Tx != nil && r.tx.common == 0 {
		r.tx.common, r.tx.commonStatements = int64(time.Since(r.tx.began)), r.tx.statements.Load()
	}
}

// markExtra adds a later part that repeats the shared authorization.
func (tx *Tx) markExtra() func() {
	start, statements := time.Now(), tx.statements.Load()
	return func() {
		tx.extra += int64(time.Since(start))
		tx.extraStatements += tx.statements.Load() - statements
	}
}
