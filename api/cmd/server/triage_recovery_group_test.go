package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTriageRecoveryStatements(t *testing.T) {
	f := seedRecovery(t, 100, 5, 2, recoveryMixed)
	rec := recoveryRecorder(t)
	for _, n := range []int{1, 4} {
		for _, busy := range []bool{false, true} {
			m := f.sweep(t, rec, n, busy, true)
			if m.counts["probe"] != 0 || m.counts["page"] != 1 {
				t.Errorf("%d teams busy=%t: %v", n, busy, m.counts)
			}
		}
	}
	// An old value inside the field interval but outside both prefixes
	// must not turn a short idle probe into a page read.
	if _, err := f.db.Exec("INSERT INTO issue_attribute_records(workspace_key,issue_id,field,value) VALUES (?,?,?,?)", f.ws.URLKey, "recovery-00000", "triageOther", "2001-01-01"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{5, 500} {
		idle := f.sweep(t, rec, n, false, true)
		if idle.counts["probe"] != 1 || idle.rows["probe"] != 0 || idle.counts["page"] != 0 || idle.counts["insert"] != 0 {
			t.Errorf("%d idle teams: %v", n, idle.counts)
		}
		busy := f.sweep(t, rec, n, true, true)
		if busy.counts["probe"] != 1 || busy.rows["probe"] != 1 || busy.counts["page"] == 0 || busy.counts["page"] > (2*n+7)/8 {
			t.Errorf("%d active sweep: %v", n, busy.counts)
		}
	}
	f.clearJobs(t)
	teams := f.enabled(25)
	for _, team := range f.teams[:20] {
		teams[team.ID] = domain.TeamSettings{}
	}
	for _, n := range []int{5, 1, 0} {
		for _, team := range f.teams[20+n : 25] {
			teams[team.ID] = domain.TeamSettings{}
		}
		var probes, pages int
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "JOIN issue_records") {
				pages++
			} else if strings.Contains(q, "FROM issue_attribute_records") {
				probes++
			}
		})
		if err := f.s.queueTriageRecovery(ctx, f.ws.URLKey, teams, f.at.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		wantProbes := 0
		if n > 4 {
			wantProbes = 1
		}
		if probes != wantProbes || pages != (n+3)/4 {
			t.Errorf("disabled teams with overdue rows, enabled=%d: probes=%d pages=%d", n, probes, pages)
		}
		f.checkJobs(t, 0)
	}
}

// Keep the single-range SQL and payload independent of the grouped reader.
// These fixtures use short field names and clear the queue before each pass.
func (f recoveryFixture) legacyRecoveryPage(t *testing.T, team string, pending bool, before time.Time, after store.TriageRecoveryCursor) store.TriageRecoveryCursor {
	t.Helper()
	field := "triageHeuristic:" + team
	if pending {
		field = "triagePending:" + team
	}
	rows, err := f.db.Query(`SELECT a.value,a.issue_id,i.creator_id
		FROM issue_attribute_records a CROSS JOIN issue_records i
		WHERE a.workspace_key=? AND a.field=? AND a.value<=? AND a.value>=?
		AND (a.value>? OR a.issue_id>?) AND i.workspace_key=a.workspace_key AND i.id=a.issue_id
		ORDER BY a.value,a.issue_id LIMIT ?`, f.ws.URLKey, field, before.UTC().Format("2006-01-02T15:04:05.000000000Z"), after.At, after.At, after.ID, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var next store.TriageRecoveryCursor
	var values []string
	var args []any
	for rows.Next() {
		var creator string
		if err := rows.Scan(&next.At, &next.ID, &creator); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(store.PostCommitJob{Subject: next.ID, UserID: creator, UseModel: true, FirstOnly: pending, RecoveryTeamID: team, Before: before})
		if err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("triage_recovery_%x", sha256.Sum256([]byte(f.ws.URLKey+"\x00"+next.ID)))
		values = append(values, "(?,?,?,?,?)")
		args = append(args, id, f.ws.URLKey, store.PostCommitTriage, before.UnixMilli(), payload)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(values) > 0 {
		if _, err := f.db.Exec("INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data) VALUES "+strings.Join(values, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	if len(values) < 8 {
		return store.TriageRecoveryCursor{}
	}
	return next
}

func TestTriageRecoveryDifferential(t *testing.T) {
	f := seedRecovery(t, 100, 5, 2, recoveryExtraPages)
	key := f.ws.URLKey
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	view, err := f.s.store.BoundedMetadataViewForWorkspacesForTesting(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	peer := &server{store: view, agent: f.s.agent}
	reader := &scaleTriageWriterFixture{reader: &scaleDatabase{reader: f.db.DB, config: store.DatabaseConfig{Driver: f.db.driver}}}
	state := func() [][][]any {
		return [][][]any{
			reader.rows(t, "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id", key),
			reader.rows(t, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key", key),
			reader.rows(t, "SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id", key),
			reader.rows(t, "SELECT * FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived", key),
			reader.rows(t, "SELECT * FROM issue_collection_counts WHERE workspace_key=?", key),
			reader.rows(t, "SELECT * FROM domain_events WHERE workspace_id=? ORDER BY id", f.ws.ID),
		}
	}
	before := state()
	jobs := func() [][]any {
		return reader.rows(t, "SELECT id,kind,due_at,attempts,claim_token,data FROM post_commit_jobs WHERE workspace_key=? AND kind='triage' ORDER BY due_at,id", key)
	}
	// Same workspace, clock and creators. Compare the complete queue in
	// claim order, including the stable IDs and serialized payloads.
	type page struct {
		team    string
		pending bool
	}
	cursors := map[page]store.TriageRecoveryCursor{}
	legacy := func(teams map[string]domain.TeamSettings, now time.Time) {
		next := map[page]store.TriageRecoveryCursor{}
		for team, settings := range teams {
			if !settings.TriageEnabled {
				continue
			}
			for _, pending := range []bool{true, false} {
				age := triageAIUpgradeRetry
				if pending {
					age = f.s.triageIntelligenceTimeout() + 30*time.Second
				}
				k := page{team, pending}
				cursor := f.legacyRecoveryPage(t, team, pending, now.Add(-age), cursors[k])
				if cursor.ID != "" {
					next[k] = cursor
				}
			}
		}
		cursors = next
	}
	teams := f.enabled(12)
	// Compare the database's usual field equality for a spelling variant.
	delete(teams, f.teams[11].ID)
	teams["RECOVERY-R011"] = domain.TeamSettings{TriageEnabled: true}
	for round := range 5 {
		now := f.at.Add(time.Hour)
		switch round {
		case 0:
			now = f.at.Add(f.s.triageIntelligenceTimeout() + 30*time.Second)
		case 1: // Pending continues while heuristic starts its first page.
			now = f.at.Add(triageAIUpgradeRetry)
		case 2:
			teams[f.teams[1].ID] = domain.TeamSettings{}
		case 3:
			teams[f.teams[1].ID] = domain.TeamSettings{TriageEnabled: true}
		}
		f.clearJobs(t)
		legacy(teams, now)
		want := jobs()
		if len(want) == 0 {
			t.Fatal("empty control queue")
		}
		f.clearJobs(t)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, s := range []*server{f.s, peer} {
			wg.Go(func() {
				<-start
				if err := s.queueTriageRecovery(ctx, key, teams, now); err != nil {
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		if got := jobs(); !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d queue differs: got %d rows, want %d", round, len(got), len(want))
		}
		if round == 0 {
			stopped, cancel := context.WithCancel(ctx)
			cancel()
			for _, s := range []*server{f.s, peer} {
				var probe, page bool
				observed := store.WithSQLStatementObserver(stopped, func(q string) {
					if strings.Contains(q, "JOIN issue_records") {
						page = true
					} else if strings.Contains(q, "FROM issue_attribute_records") {
						probe = true
					}
				})
				if err := s.queueTriageRecovery(observed, key, teams, now); !errors.Is(err, context.Canceled) || !probe || !page {
					t.Fatalf("canceled sweep: probe=%t page=%t err=%v", probe, page, err)
				}
			}
		}
	}
	f.clearJobs(t)
	// One successful page remains committed when the next insert is
	// canceled. The next sweep must recover the unfinished range.
	single := &server{store: f.s.store, agent: f.s.agent}
	partial, stop := context.WithCancel(ctx)
	defer stop()
	inserts := 0
	partial = store.WithSQLStatementObserver(partial, func(q string) {
		if strings.HasPrefix(q, "INSERT INTO post_commit_jobs") {
			inserts++
			if inserts == 2 {
				stop()
			}
		}
	})
	two := f.enabled(2)
	now := f.at.Add(time.Hour)
	if err := single.queueTriageRecovery(partial, key, two, now); !errors.Is(err, context.Canceled) || inserts != 2 || len(jobs()) != 8 {
		t.Fatalf("partial sweep inserts=%d jobs=%d err=%v", inserts, len(jobs()), err)
	}
	if err := single.queueTriageRecovery(ctx, key, two, now); err != nil || len(jobs()) != 17 {
		t.Fatalf("resume jobs=%d err=%v", len(jobs()), err)
	}
	f.clearJobs(t)
	f.s.agent.Enabled = false
	if err := f.s.queueTriageRecovery(ctx, key, teams, f.at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.checkJobs(t, 0)
	if !reflect.DeepEqual(state(), before) {
		t.Fatal("recovery changed issues, versions, history, counts or events")
	}
}
