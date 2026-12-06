package store

import (
	"context"
	"os"
	"strings"
	"time"
)

func sessionTouchInterval() time.Duration {
	value := strings.TrimSpace(os.Getenv("FLOW_SESSION_TOUCH_INTERVAL"))
	if value == "0" {
		return 0
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval <= 0 || interval > time.Minute {
		return time.Minute
	}
	return interval
}

func sessionTouchDue(lastSeenRaw string, now time.Time, interval time.Duration) bool {
	lastSeen, err := time.Parse(time.RFC3339Nano, lastSeenRaw)
	return interval == 0 || err != nil || now.Sub(lastSeen) >= interval
}

func (s *SQLiteStore) touchSession(ctx context.Context, hash, lastSeenRaw string, now time.Time) {
	interval := sessionTouchInterval()
	if !sessionTouchDue(lastSeenRaw, now, interval) {
		return
	}
	// Activity is best effort, as before. Compare the value read by authentication
	// so only one replica can touch it; compare elapsed time in Go, not in SQL.
	if interval == 0 {
		_, _ = s.db.ExecContext(ctx, `UPDATE auth_sessions SET last_seen_at=? WHERE token_hash=?`, formatStoredTime(now), hash)
		return
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE auth_sessions SET last_seen_at=? WHERE token_hash=? AND last_seen_at=?`, formatStoredTime(now), hash, lastSeenRaw)
}

type sessionTouch struct {
	target     *SQLiteStore
	hash, seen string
	at         time.Time
}

func (s *SQLiteStore) queueSessionTouch(hash, seen string, at time.Time) {
	if !sessionTouchDue(seen, at, sessionTouchInterval()) {
		return
	}
	target := s
	s = s.workerOwner()
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.workersClosed || s.sessionTouchKeys[hash] {
		return
	}
	if s.sessionTouches == nil {
		s.sessionTouches = make(chan credentialActivity[sessionTouch], 256)
		s.sessionTouchKeys = make(map[string]bool)
		s.workers.Add(1)
		go s.runSessionTouches()
	}
	select {
	case s.sessionTouches <- credentialActivity[sessionTouch]{work: sessionTouch{target, hash, seen, at}}:
		s.sessionTouchKeys[hash] = true
	default:
	}
}

func (s *SQLiteStore) runSessionTouches() {
	defer s.workers.Done()
	ctx := s.WorkerContext()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case activity := <-s.sessionTouches:
			if activity.drained != nil {
				close(activity.drained)
				continue
			}
			pending := activity.work
			pass, cancel := context.WithTimeout(ctx, 2*time.Second)
			// Always compare the value read by authentication. A delayed touch
			// must not replace a newer timestamp or recreate a revoked session.
			_, _ = pending.target.db.ExecContext(pass, `UPDATE auth_sessions SET last_seen_at=? WHERE token_hash=? AND last_seen_at=?`, formatStoredTime(pending.at), pending.hash, pending.seen)
			cancel()
			s.workerMu.Lock()
			delete(s.sessionTouchKeys, pending.hash)
			s.workerMu.Unlock()
		}
	}
}
