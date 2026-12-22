//go:build loadtest

package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

// loadRigEpochMove is a transaction that committed under a new policy epoch.
// Records counts what it wrote, by kind and by new, changed or deleted. It
// holds no ids, names or contents.
type loadRigEpochMove struct {
	// AtMs counts from the start of the measured window. A move before it
	// is negative.
	AtMs    int64          `json:"atMs"`
	Steps   int64          `json:"steps"`
	Records map[string]int `json:"records"`
}

type loadRigEpochReport struct {
	Capture       string `json:"capture"`
	Triggers      int    `json:"triggers"`
	BeforeTraffic int64  `json:"beforeTraffic"`
	Start         int64  `json:"start"`
	End           int64  `json:"end"`
	AfterDrain    int64  `json:"afterDrain"`
	// Unattributed steps have no numbered journal transaction.
	Unattributed int64              `json:"unattributed"`
	Moves        []loadRigEpochMove `json:"moves"`
	Failures     []string           `json:"failures,omitempty"`
}

// loadRigEpochs reads the shared database, not a replica: once before the
// traffic, at both ends of the measured window and after the last request.
type loadRigEpochs struct {
	db          *sql.DB
	driver      string
	workspaceID string
	head        int64
	report      loadRigEpochReport
}

func newLoadRigEpochs(t *testing.T, config store.DatabaseConfig, workspaceID string) *loadRigEpochs {
	t.Helper()
	if config.URL == "" && config.Path == "" {
		return nil // the drive runs without access to the database
	}
	database := &scaleDatabase{config: config}
	e := &loadRigEpochs{db: database.sqlDB(t), driver: config.Driver, workspaceID: workspaceID}
	t.Cleanup(func() { _ = e.db.Close() })
	e.report.Moves = []loadRigEpochMove{}
	ctx := t.Context()
	e.report.Capture = "triggers"
	if config.Driver == "mysql" {
		e.scan(ctx, "capture", `SELECT mode FROM record_journal_capture WHERE id=1`, nil, &e.report.Capture)
		e.scan(ctx, "triggers", `SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=DATABASE() AND TRIGGER_NAME LIKE 'flow_rj_%'`, nil, &e.report.Triggers)
	}
	// Transactions that commit between these reads are counted, not lost.
	e.scan(ctx, "journal head", `SELECT COALESCE(MAX(head),0) FROM workspace_record_journal_heads WHERE workspace_id=?`, []any{workspaceID}, &e.head)
	e.report.BeforeTraffic = e.epoch(ctx)
	return e
}

func (e *loadRigEpochs) scan(ctx context.Context, name, query string, args []any, target any) {
	if e.driver == "postgres" || e.driver == "postgresql" {
		query = strings.Replace(query, "?", "$1", 1)
	}
	if err := e.db.QueryRowContext(ctx, query, args...).Scan(target); err != nil {
		e.report.Failures = append(e.report.Failures, name)
	}
}

func (e *loadRigEpochs) epoch(ctx context.Context) int64 {
	var value int64
	e.scan(ctx, "epoch", `SELECT COALESCE(MAX(epoch),0) FROM workspace_authz_epochs WHERE workspace_id=?`, []any{e.workspaceID}, &value)
	return value
}

type loadRigEpochRow struct {
	epoch   int64
	at      time.Time
	records map[string]int
}

func (e *loadRigEpochs) finish(ctx context.Context, measuredStart time.Time) {
	e.report.AfterDrain = e.epoch(ctx)
	query := `SELECT authz_epoch,created_at,payload FROM record_journal WHERE workspace_id=? AND seq>` + strconv.FormatInt(e.head, 10)
	if e.driver == "postgres" || e.driver == "postgresql" {
		query = strings.Replace(query, "?", "$1", 1)
	}
	rows, err := e.db.QueryContext(ctx, query, e.workspaceID)
	if err != nil {
		e.report.Failures = append(e.report.Failures, "journal")
		return
	}
	defer rows.Close()
	var found []loadRigEpochRow
	for rows.Next() {
		var epoch, at string
		var raw []byte
		if err := rows.Scan(&epoch, &at, &raw); err != nil {
			e.report.Failures = append(e.report.Failures, "journal row")
			return
		}
		row, err := loadRigEpochRecords(epoch, at, raw)
		if err != nil {
			e.report.Failures = append(e.report.Failures, "journal row")
			return
		}
		found = append(found, row)
	}
	if rows.Err() != nil {
		e.report.Failures = append(e.report.Failures, "journal")
	}
	e.report.Moves, e.report.Unattributed = loadRigEpochMoves(found, e.report.BeforeTraffic, e.report.AfterDrain, measuredStart)
}

func loadRigEpochRecords(epoch, at string, raw []byte) (loadRigEpochRow, error) {
	row := loadRigEpochRow{records: map[string]int{}}
	var err error
	if row.epoch, err = strconv.ParseInt(epoch[strings.LastIndex(epoch, ":")+1:], 10, 64); err != nil {
		return row, err
	}
	if row.at, err = time.Parse(time.RFC3339Nano, at); err != nil {
		return row, err
	}
	var change store.CommittedChange
	if err := json.Unmarshal(raw, &change); err != nil {
		return row, err
	}
	for _, record := range change.Records {
		state := "changed"
		if record.Deleted {
			state = "deleted"
		} else if record.Version == "1" {
			state = "new"
		}
		row.records[record.Key.Kind+" "+state]++
	}
	for _, kind := range change.Invalidations {
		row.records[kind+" invalidated"]++
	}
	return row, nil
}

// loadRigEpochMoves names the transaction behind each new epoch. The mover
// holds the epoch row until its commit, so it is the first to record the new
// value; every other transaction can only read it later.
func loadRigEpochMoves(rows []loadRigEpochRow, before, after int64, start time.Time) ([]loadRigEpochMove, int64) {
	slices.SortStableFunc(rows, func(a, b loadRigEpochRow) int {
		return cmp.Or(cmp.Compare(a.epoch, b.epoch), a.at.Compare(b.at))
	})
	moves := []loadRigEpochMove{}
	current, attributed := before, int64(0)
	for _, row := range rows {
		if row.epoch <= current {
			continue
		}
		moves = append(moves, loadRigEpochMove{AtMs: row.at.Sub(start).Milliseconds(), Steps: row.epoch - current, Records: row.records})
		attributed += row.epoch - current
		current = row.epoch
	}
	return moves, after - before - attributed
}

func (r *loadRigEpochReport) markdown() string {
	var out strings.Builder
	fmt.Fprintf(&out, "\n## Policy epoch\n\nCapture %s, %d triggers. Before the traffic %d, measured window %d to %d, after the drain %d. Unattributed steps %d.\n",
		r.Capture, r.Triggers, r.BeforeTraffic, r.Start, r.End, r.AfterDrain, r.Unattributed)
	if len(r.Failures) > 0 {
		fmt.Fprintf(&out, "\nFailed reads: %s\n", strings.Join(r.Failures, ", "))
	}
	out.WriteString("\n| At ms | Steps | Records |\n|---|---|---|\n")
	for _, move := range r.Moves {
		var records []string
		for _, kind := range slices.Sorted(maps.Keys(move.Records)) {
			records = append(records, fmt.Sprintf("%s %d", kind, move.Records[kind]))
		}
		fmt.Fprintf(&out, "| %d | %d | %s |\n", move.AtMs, move.Steps, strings.Join(records, ", "))
	}
	return out.String()
}

func TestLoadRigEpochMoves(t *testing.T) {
	start := time.Now()
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	rows := []loadRigEpochRow{
		// Numbered before the transaction that moved the epoch to 6.
		{6, at(30), map[string]int{"issues changed": 1}},
		{6, at(20), map[string]int{"users new": 1}},
		{5, at(40), map[string]int{"comments new": 1}},
		{8, at(-10), map[string]int{"@authz changed": 1}},
	}
	moves, unattributed := loadRigEpochMoves(rows, 5, 9, start)
	if len(moves) != 2 || moves[0].AtMs != 20 || moves[0].Steps != 1 || moves[0].Records["users new"] != 1 ||
		moves[1].AtMs != -10 || moves[1].Steps != 2 || unattributed != 1 {
		t.Fatalf("moves=%+v unattributed=%d", moves, unattributed)
	}
	row, err := loadRigEpochRecords("generation:7", "2026-01-02T03:04:05.000000006Z",
		[]byte(`{"records":[{"key":{"kind":"users","id":"a"},"version":"1"},{"key":{"kind":"projects","id":"b"},"version":"4"},{"key":{"kind":"projects","id":"c"},"version":"2","deleted":true}],"invalidations":["workspace"]}`))
	if err != nil || row.epoch != 7 || !maps.Equal(row.records, map[string]int{"users new": 1, "projects changed": 1, "projects deleted": 1, "workspace invalidated": 1}) {
		t.Fatalf("row=%+v err=%v", row, err)
	}
}
