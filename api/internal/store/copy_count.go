package store

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// Load rig counters for the installed copy beside a SQL snapshot. They change
// no decision and keep no record content.

type copyRelation string

const (
	copyExact   copyRelation = "exact"   // holds the snapshot's revision
	copyNewer   copyRelation = "newer"   // holds a later revision
	copyOlder   copyRelation = "older"   // holds an earlier revision
	copyMarked  copyRelation = "marked"  // the revision would do, but a commit is known to be missing
	copyUnknown copyRelation = "unknown" // no copy, no known revision, or another workspace
)

// behind is what the catch-up calls behind: no installed copy is known to hold
// every write up to the snapshot.
func (r copyRelation) behind() bool { return r != copyExact && r != copyNewer }

// copyRelation compares both installed copies, the resident policy and the
// logical source, with a snapshot. The one that would serve it best counts.
func (s *SQLiteStore) copyRelation(workspace string, want copyStamp) copyRelation {
	r := s.metadataResidency
	if r == nil {
		return copyUnknown
	}
	of := func(stamp copyStamp) copyRelation {
		switch {
		case stamp.workspaceID != want.workspaceID || stamp.revision < 0 || want.revision < 0:
			return copyUnknown
		case stamp.revision == want.revision:
			return copyExact
		case stamp.revision > want.revision:
			return copyNewer
		}
		return copyOlder
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	policy, logical := copyUnknown, copyUnknown
	if stamp, known := r.stamps[workspace]; known {
		policy = of(stamp)
	}
	if source := r.logical[workspace]; source != nil {
		if logical = of(source.Stamp()); source.behind.Load() && !logical.behind() {
			logical = copyMarked
		}
	}
	for _, best := range []copyRelation{copyExact, copyNewer, copyMarked, copyOlder} {
		if policy == best || logical == best {
			return best
		}
	}
	return copyUnknown
}

// countPolicyCopy notes one snapshot. before is the relation when the snapshot
// had its revision, the one now is that at the decision to read SQL.
func (s *SQLiteStore) countPolicyCopy(workspace string, stamp copyStamp, before copyRelation, fromSQL bool) {
	openCopyLags.note(copyLagKey{s, workspace}, stamp, before.behind(), time.Now())
	if !fromSQL {
		countSave("copy.installed", 1)
		return
	}
	now := s.copyRelation(workspace, stamp)
	countSave("copy.sql."+string(now), 1)
	if now != before {
		countSave("copy.moved."+string(before)+"-"+string(now), 1)
	}
}

// copyLags follows, per workspace, how long snapshots of ONE revision find the
// copy behind. The revision stands still, so no write was committed in that time.
// A stretch starts with the first snapshot that sees it: the copy can have been
// behind a little longer.
type copyLags struct {
	mu   sync.Mutex
	open map[copyLagKey]copyLag
}

type copyLagKey struct {
	store     *SQLiteStore
	workspace string
}

var openCopyLags copyLags

type copyLag struct {
	stamp       copyStamp
	since, last time.Time
}

func (l *copyLags) note(key copyLagKey, stamp copyStamp, behind bool, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lag, open := l.open[key]
	same := open && lag.stamp == stamp
	if open && !same && metadataStampPrecedes(stamp, lag.stamp) {
		return // A snapshot from before the revision that is being followed.
	}
	switch {
	case same && behind:
		lag.last = now
	case same:
		countCopyLag("caught", lag, now)
		delete(l.open, key)
		return
	default:
		if open {
			countCopyLag("written", lag, now) // The next write ends the stretch.
			delete(l.open, key)
		}
		if !behind {
			return
		}
		lag = copyLag{stamp, now, now}
	}
	if l.open == nil {
		l.open = map[copyLagKey]copyLag{}
	}
	l.open[key] = lag
}

// countCopyLag has buckets that grow by the square root of two from 1 ms.
//
// d is the time in which snapshots saw the copy behind. Between the last of
// them and the end nobody looked, so that gap is kept apart.
func countCopyLag(end string, lag copyLag, now time.Time) {
	d, gap := lag.last.Sub(lag.since), now.Sub(lag.last)
	bucket := 0
	if d > time.Millisecond {
		bucket = int(math.Ceil(2 * math.Log2(float64(d)/1e6)))
	}
	countSave("copyLag."+end, 1)
	countSave("copyLag."+end+".nanos", int64(d))
	countSave(fmt.Sprintf("copyLag.%s~%d", end, bucket), 1)
	if d > time.Second {
		countSave("copyLag."+end+".over1s", 1)
	}
	if d+gap > time.Second {
		countSave("copyLag."+end+".over1sWithGap", 1)
	}
	if d+gap > 200*time.Millisecond { // Shorter ones are only in the buckets.
		countSave(fmt.Sprintf("copyLag.each|%s|%s|revision %d|seen behind for %d ms|then unseen for %d ms", lag.since.UTC().Format("15:04:05.000"), end,
			lag.stamp.revision, d.Milliseconds(), gap.Milliseconds()), 1)
	}
}

// CopyLagNow returns how long the longest open stretch was seen so far, and
// how many are open.
func CopyLagNow() (longest time.Duration, open int64) {
	openCopyLags.mu.Lock()
	defer openCopyLags.mu.Unlock()
	for _, lag := range openCopyLags.open {
		longest = max(longest, lag.last.Sub(lag.since))
	}
	return longest, int64(len(openCopyLags.open))
}

type refreshOriginKey struct{}

// WithRefreshOrigin names who asked for a refresh of the installed copy.
func WithRefreshOrigin(ctx context.Context, origin string) context.Context {
	return context.WithValue(ctx, refreshOriginKey{}, origin)
}

type refreshCountKey struct{}

// CountRefresh follows one refresh of the installed copy: its end, its time and
// its statements by text. Statements have placeholders, no values.
func CountRefresh(ctx context.Context) (context.Context, func(error)) {
	origin, _ := ctx.Value(refreshOriginKey{}).(string)
	if origin == "" {
		origin = "event"
	}
	start := time.Now()
	countSave("refresh."+origin+".run", 1)
	return context.WithValue(ctx, refreshCountKey{}, origin), func(err error) {
		if err != nil {
			countSave("refresh."+origin+".failed", 1)
		}
		countSave("refresh."+origin+".nanos", int64(time.Since(start)))
	}
}

// CountRefreshAsk notes whether a caller started a refresh or joined one.
func CountRefreshAsk(origin string, joined bool) {
	if joined {
		countSave("refresh."+origin+".joined", 1)
	} else {
		countSave("refresh."+origin+".started", 1)
	}
}

func countRefreshStatement(ctx context.Context, query string) {
	origin, _ := ctx.Value(refreshCountKey{}).(string)
	if origin == "" {
		return
	}
	text := strings.Join(strings.Fields(query), " ")
	countSave("refresh."+origin+".sql|"+text[:min(len(text), 110)], 1)
}
