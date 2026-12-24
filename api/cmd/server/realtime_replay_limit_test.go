package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func replayLimitDB(t *testing.T, d *scaleDatabase) scaleDB {
	t.Helper()
	driver := d.config.Driver
	if driver == "postgresql" {
		driver = "postgres"
	}
	return scaleDB{DB: d.sqlDB(t), driver: driver}
}

func seedReplayRows(t *testing.T, d *scaleDatabase, count int, journal bool) int64 {
	t.Helper()
	db := replayLimitDB(t, d)
	table := "workspace_event_seq"
	insert := "INSERT INTO domain_events(id,workspace_id,event_type,aggregate_id,payload,created_at,seq) VALUES "
	row := "(?,?,'workspace_preferences.updated','workspace',?,?,?),"
	payload := []byte("{}")
	if journal {
		table = "workspace_record_journal_heads"
		insert = "INSERT INTO record_journal(id,workspace_id,authz_epoch,payload,created_at,seq) VALUES "
		row = "(?,?,'1',?,?,?),"
		payload = []byte(`{"invalidations":["workspace"]}`)
	}
	var head int64
	err := db.QueryRow("SELECT COALESCE(MAX(head),0) FROM "+table+" WHERE workspace_id=?", d.workspaceID).Scan(&head)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		if _, err := tx.Exec(db.rebind(query), args...); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for offset := 0; offset < count; {
		n := min(100, count-offset)
		var args []any
		for range n {
			offset++
			seq := head + int64(offset)
			args = append(args, fmt.Sprintf("%s-%d", d.workspaceID, seq), d.workspaceID, payload, now, seq)
		}
		exec(insert+strings.TrimSuffix(strings.Repeat(row, n), ","), args...)
	}
	if head == 0 {
		exec("INSERT INTO "+table+"(workspace_id,head,pruned) SELECT ?,0,0 WHERE NOT EXISTS (SELECT 1 FROM "+table+" WHERE workspace_id=?)", d.workspaceID, d.workspaceID)
	}
	exec("UPDATE "+table+" SET head=? WHERE workspace_id=?", head+int64(count), d.workspaceID)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return head
}

func TestRealtimeReplayLimit(t *testing.T) {
	d := newScaleDatabase(t)
	const limit = 10000
	start := seedReplayRows(t, d, 10049, false)
	head := start + 10049
	s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
	r := scaleRequest(d.key, d.users[0])
	r = r.WithContext(store.WithStreamWorkspace(r.Context(), d.key, d.workspaceID))
	for _, distance := range []int64{0, 64, 65, limit - 1, limit} {
		t.Run(fmt.Sprint(distance), func(t *testing.T) {
			var pages, statements int
			ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
				statements++
				if strings.Contains(q, "FROM domain_events") {
					pages++
				}
			})
			w := httptest.NewRecorder()
			cursor, ok := s.replayChanges(w, r.WithContext(ctx), d.workspaceID, head-distance, w)
			if !ok || cursor != head || pages != int((distance+63)/64) {
				t.Fatalf("cursor=%d want %d, ok=%t pages=%d", cursor, head, ok, pages)
			}
			// One head lookup, an optional stale-sequencing lookup, and
			// one membership read for each visible settings change.
			want := 1 + pages + int(distance)
			if d.config.Driver != "sqlite" {
				want++
			}
			if statements != want {
				t.Fatalf("got %d statements, want %d", statements, want)
			}
			seq := head - distance
			for line := range strings.SplitSeq(w.Body.String(), "\n") {
				raw, found := strings.CutPrefix(line, "data: ")
				if !found {
					continue
				}
				seq++
				var event domain.RealtimeEvent
				if err := json.Unmarshal([]byte(raw), &event); err != nil || event.Seq != seq || event.Type != "workspace_preferences.updated" {
					t.Fatalf("want event %d, got %d %s err=%v", seq, event.Seq, event.Type, err)
				}
			}
			if seq != head {
				t.Fatalf("last event %d want %d", seq, head)
			}
		})
	}
	for _, distance := range []int64{limit + 1, 10048} {
		t.Run(fmt.Sprint(distance), func(t *testing.T) {
			w := httptest.NewRecorder()
			cursor, ok := s.replayChanges(w, r, d.workspaceID, head-distance, w)
			if !ok || cursor != head || bytes.Count(w.Body.Bytes(), []byte("data: ")) != 1 || !bytes.Contains(w.Body.Bytes(), []byte("workspace.resync_required")) {
				t.Fatalf("expected only a reset at %d for distance %d, got cursor %d", head, distance, cursor)
			}
		})
	}
	for _, clients := range []int{1, 100} {
		t.Run(fmt.Sprintf("over/%d", clients), func(t *testing.T) {
			if clients == 100 {
				// A visible event per page, with the other rows filtered before delivery.
				if _, err := replayLimitDB(t, d).Exec("UPDATE domain_events SET event_type='api_key.used' WHERE workspace_id=? AND seq>? AND (seq-?) % 64 <> 1", d.workspaceID, start, start); err != nil {
					t.Fatal(err)
				}
			}
			budget := s.realtime.budget
			budget.peak.Store(0)
			var statements, pages, events, resyncs, failed atomic.Int64
			ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
				statements.Add(1)
				if strings.Contains(q, "FROM domain_events") {
					pages.Add(1)
				}
			})
			gate := make(chan struct{})
			var ready, wg sync.WaitGroup
			ready.Add(clients)
			for range clients {
				wg.Go(func() {
					w := httptest.NewRecorder()
					ready.Done()
					<-gate
					_, ok := s.replayChanges(w, r.WithContext(ctx), d.workspaceID, start, w)
					data := w.Body.Bytes()
					resets := bytes.Count(data, []byte(`"type":"workspace.resync_required"`))
					events.Add(int64(bytes.Count(data, []byte("data: ")) - resets))
					resyncs.Add(int64(resets))
					if !ok || resets != 1 || !bytes.HasPrefix(data, []byte("id: resync_")) {
						failed.Add(1)
					}
				})
			}
			ready.Wait()
			close(gate)
			wg.Wait()
			t.Logf("clients=%d statements=%d pages=%d peak=%d events=%d resyncs=%d failed=%d", clients, statements.Load(), pages.Load(), budget.peak.Load(), events.Load(), resyncs.Load(), failed.Load())
			want := int64(clients)
			if d.config.Driver != "sqlite" {
				want *= 2
			}
			if statements.Load() != want || pages.Load() != 0 || budget.peak.Load() != 0 || budget.used.Load() != 0 || events.Load() != 0 || resyncs.Load() != int64(clients) || failed.Load() != 0 {
				t.Error("expected one resync per stream without replay work")
			}
		})
	}
}

func TestRealtimeReplayLimitJournal(t *testing.T) {
	d := newScaleDatabase(t)
	const limit = 10000
	start := seedReplayRows(t, d, limit+1, true)
	s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
	for _, tc := range []struct {
		distance int64
		surface  string
	}{{limit + 1, ""}, {limit + 1, "projects-page"}, {limit, "initiatives-page"}} {
		t.Run(fmt.Sprint(tc.distance, tc.surface), func(t *testing.T) {
			since := start + limit + 1 - tc.distance
			r := scaleRequest(d.key, d.users[0])
			r.URL.RawQuery += "&sync=2&surface=" + tc.surface
			r = s.attachSyncStream(r, d.workspaceID, since)
			var reads atomic.Int64
			ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
				if strings.Contains(q, "FROM record_journal WHERE workspace_id=? AND seq>?") {
					reads.Add(1)
				}
			})
			w := httptest.NewRecorder()
			cursor, ok := s.replayChanges(w, r.WithContext(ctx), d.workspaceID, since, w)
			if !ok {
				t.Fatalf("journal replay stopped at %d", cursor)
			}
			if tc.distance > limit {
				if bytes.Count(w.Body.Bytes(), []byte("data: ")) != 1 || !bytes.Contains(w.Body.Bytes(), []byte(`"type":"workspace.resync_required"`)) || reads.Load() > 1 {
					t.Fatalf("expected one resync, got %d frames and %d journal reads", bytes.Count(w.Body.Bytes(), []byte("data: ")), reads.Load())
				}
				return
			}
			seq := since
			for line := range strings.SplitSeq(w.Body.String(), "\n") {
				if id, found := strings.CutPrefix(line, "id: "); found {
					seq++
					if id != strconv.FormatInt(seq, 10) {
						t.Fatalf("journal cursor %s want %d", id, seq)
					}
				}
			}
			if seq != start+limit+1 || cursor != seq {
				t.Fatalf("journal ended at %d cursor=%d", seq, cursor)
			}
		})
	}
}

func TestRealtimeReplayLimitLiveHandoff(t *testing.T) {
	d := newScaleDatabase(t)
	start := seedReplayRows(t, d, 65, false)
	s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
	r := scaleRequest(d.key, d.users[0])
	sub, stop := s.realtime.subscribeTransport(d.key, d.workspaceID, "", true, s.realtime.budget.acquire)
	defer stop()
	var once sync.Once
	// Commit after the window opens, before its first page is read.
	ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
		if strings.Contains(q, "FROM domain_events") {
			once.Do(func() {
				head := seedReplayRows(t, d, 1, false)
				s.realtime.publish(d.key, domain.RealtimeEvent{ID: fmt.Sprintf("%s-%d", d.workspaceID, head+1), Seq: head + 1, Type: "workspace_preferences.updated"})
			})
		}
	})
	w := httptest.NewRecorder()
	cursor, ok := s.replayChanges(w, r.WithContext(ctx), d.workspaceID, start, w)
	if !ok || cursor != start+65 {
		t.Fatalf("replay cursor=%d ok=%t", cursor, ok)
	}
	batch := drainRealtime(sub.channel)
	if len(batch) != 1 || !s.writeRealtimeBatch(w, r, sub, batch, true, cursor) || bytes.Count(w.Body.Bytes(), []byte("data: ")) != 66 || bytes.Count(w.Body.Bytes(), []byte(fmt.Sprintf(`"seq":%d,`, start+66))) != 1 {
		t.Fatal("expected one live change following the replay")
	}
	// The first page can be complete even when the next page has a gap.
	if _, err := replayLimitDB(t, d).Exec("DELETE FROM domain_events WHERE workspace_id=? AND seq=?", d.workspaceID, start+65); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	cursor, ok = s.replayChanges(w, r, d.workspaceID, start, w)
	if !ok || cursor != start+66 || bytes.Count(w.Body.Bytes(), []byte("data: ")) != 65 || bytes.Count(w.Body.Bytes(), []byte("workspace.resync_required")) != 1 {
		t.Fatalf("expected one page and a reset at %d, got cursor %d", start+66, cursor)
	}
	checkReplayReset(t, w, cursor, 0)
	// A missing number within a page invalidates that page.
	if _, err := replayLimitDB(t, d).Exec("DELETE FROM domain_events WHERE workspace_id=? AND seq=?", d.workspaceID, start+2); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	if _, ok := s.replayChanges(w, r, d.workspaceID, start, w); !ok || bytes.Count(w.Body.Bytes(), []byte("data: ")) != 1 || !bytes.Contains(w.Body.Bytes(), []byte(`"type":"workspace.resync_required"`)) {
		t.Fatal("expected a resync for a gap")
	}
}

func TestRealtimeReplayAboveHead(t *testing.T) {
	for _, journal := range []bool{false, true} {
		t.Run(fmt.Sprintf("journal=%t", journal), func(t *testing.T) {
			d := newScaleDatabase(t)
			head := seedReplayRows(t, d, 1, journal) + 1
			since := head + 100
			s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
			r := scaleRequest(d.key, d.users[0])
			if journal {
				r.URL.RawQuery += "&sync=2"
				r = s.attachSyncStream(r, d.workspaceID, since)
			}
			sub, stop := s.realtime.subscribeTransport(d.key, d.workspaceID, "", true, s.realtime.budget.acquire)
			defer stop()
			w := httptest.NewRecorder()
			cursor, ok := s.replayChanges(w, r, d.workspaceID, since, w)
			if !ok || bytes.Count(w.Body.Bytes(), []byte("data: ")) != 1 || !bytes.Contains(w.Body.Bytes(), []byte(`"type":"workspace.resync_required"`)) {
				t.Fatal("expected a single resync")
			}
			if cursor != head {
				t.Errorf("cursor=%d, want head %d", cursor, head)
			}
			w.Body.Reset()
			seq := seedReplayRows(t, d, 1, journal) + 1
			event := domain.RealtimeEvent{ID: fmt.Sprintf("%s-%d", d.workspaceID, seq), Seq: seq, Type: "workspace_preferences.updated"}
			want := fmt.Sprintf(`"seq":%d,`, seq)
			if journal {
				event.Type = "issue.updated"
				want = fmt.Sprintf("id: %d\n", seq)
			}
			s.realtime.publish(d.key, event)
			if !s.writeRealtimeBatch(w, r, sub, drainRealtime(sub.channel), true, cursor) || bytes.Count(w.Body.Bytes(), []byte("data: ")) != 1 || !bytes.Contains(w.Body.Bytes(), []byte(want)) {
				t.Fatalf("expected one live change at %d, got %.300s", seq, w.Body.String())
			}
		})
	}
}

func checkReplayReset(t *testing.T, w *httptest.ResponseRecorder, cursor int64, schema int) {
	t.Helper()
	var event struct {
		Type    string
		Payload struct {
			Cursor string
			Schema int
		}
	}
	body := w.Body.Bytes()
	at := bytes.LastIndex(body, []byte("data: "))
	if at < 0 || json.Unmarshal(body[at+len("data: "):], &event) != nil || event.Type != "workspace.resync_required" ||
		event.Payload.Cursor != strconv.FormatInt(cursor, 10) || event.Payload.Schema != schema {
		t.Fatalf("want replay reset at %d for schema %d, got %+v", cursor, schema, event)
	}
}

func TestRealtimeReplayFinalPage(t *testing.T) {
	t.Run("events", func(t *testing.T) {
		d := newScaleDatabase(t)
		s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
		r := scaleRequest(d.key, d.users[0])
		const count = 10000
		start := seedReplayRows(t, d, count, false)
		// The first record occupies a page by itself. The other pages
		// cannot reach the head, even though the count fits.
		db := replayLimitDB(t, d)
		if _, err := db.Exec("UPDATE domain_events SET event_type='api_key.used',payload=? WHERE workspace_id=? AND seq=?", []byte(`{"value":"`+strings.Repeat("a", 1<<20)+`"}`), d.workspaceID, start+1); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE domain_events SET event_type='api_key.used' WHERE workspace_id=? AND seq>?", d.workspaceID, start+1); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		cursor, ok := s.replayChanges(w, r, d.workspaceID, start, w)
		if !ok || cursor != start+count || bytes.Count(w.Body.Bytes(), []byte("workspace.resync_required")) != 1 {
			t.Fatalf("event reset at %d, want %d", cursor, start+count)
		}
		checkReplayReset(t, w, cursor, 0)
	})
	t.Run("journal", func(t *testing.T) {
		d := newScaleDatabase(t)
		s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
		r := scaleRequest(d.key, d.users[0])
		start := seedReplayRows(t, d, maxReplayPages+1, true)
		r.URL.RawQuery += "&sync=2"
		reads := 0
		// Return one real transaction per page as on a byte-limited read.
		journal := scaleJournalFunc(func(ctx context.Context, workspace, after string, limit, maxBytes int) (store.CommittedPage, error) {
			reads++
			return d.repo.ReadCommittedChanges(ctx, workspace, after, 1, maxBytes)
		})
		w := httptest.NewRecorder()
		cursor, ok := s.replaySyncJournal(w, s.attachSyncStream(r, d.workspaceID, start), journal, start)
		if !ok || reads != maxReplayPages || cursor != start+maxReplayPages+1 || bytes.Count(w.Body.Bytes(), []byte("workspace.resync_required")) != 1 {
			t.Fatalf("journal reset at %d, want %d", cursor, start+maxReplayPages+1)
		}
		checkReplayReset(t, w, cursor, 2)
	})
}

func TestRealtimeReplayRestoredStream(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			for _, query := range []string{"?issues=paged", "?issues=paged&sync=2"} {
				stream := openScopeStream(t, f.admin, f.host.URL, f.data.Workspace.URLKey, query, "9007199254740991")
				defer stream.close()
				stream.waitFor(t, "workspace.resync_required")
				scopeWait(t, "a fresh connection after restoring the workspace", stream.ended)
				if len(stream.all()) != 2 {
					t.Fatalf("expected greeting and reset, got %d frames", len(stream.all()))
				}
			}
		})
	}
}
