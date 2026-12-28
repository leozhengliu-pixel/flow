package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Replay the product statement verbatim. For the baseline expand its
// bound alternatives into the old UNION of individually visible branches.
// Leave the caller's CTEs, filters, index hints, order and cap intact.
func candidatePerTermStatement(t *testing.T, db scaleDB, product candidateStatement) candidateStatement {
	t.Helper()
	if db.driver == "sqlite" {
		return product // The same trigram OR and short-term branches in both runs.
	}
	const open = "SELECT hit.issue_id FROM ("
	const join = ") hit JOIN issue_records vis"
	const close = " OR vis.id IN (SELECT id FROM shared_issues))"
	const head = "SELECT s.issue_id FROM issue_search_documents s WHERE s.workspace_key=? AND "
	q := product.query
	if db.driver == "postgres" {
		q = regexp.MustCompile(`\$[0-9]+`).ReplaceAllString(q, "?")
	}
	nargs := func(text string) int { return strings.Count(text, "?") }
	before, rest, ok := strings.Cut(q, open)
	hits, rest, joined := strings.Cut(rest, join)
	teams, after, scoped := strings.Cut(rest, close)
	if !ok || !joined || !scoped || strings.Count(q, open) != 1 || db.rebind(q) != product.query || nargs(q) != len(product.args) {
		t.Fatal("unexpected candidate statement")
	}
	pos := nargs(before)
	args := slices.Clone(product.args[:pos])
	visibility := join + teams + close
	end := pos + nargs(hits)
	visible := product.args[end : end+nargs(visibility)]
	if len(visible) != 28 {
		t.Fatal("expected workspace and 27 visible teams")
	}
	var branches []string
	add := func(hit string, workspace, term any) {
		branches = append(branches, open+hit+visibility)
		args = append(args, workspace, term)
		args = append(args, visible...)
	}
	if db.driver == "postgres" {
		body, ok := strings.CutPrefix(hits, head+"(")
		if !ok || !strings.HasSuffix(body, ")") {
			t.Fatal("unexpected substring query")
		}
		workspace := product.args[pos]
		pos++
		for _, match := range strings.Split(strings.TrimSuffix(body, ")"), " OR ") {
			add(head+match, workspace, product.args[pos])
			pos++
		}
	} else {
		for _, hit := range strings.Split(hits, " UNION ") {
			if !strings.HasPrefix(hit, head) || nargs(hit) != 2 {
				t.Fatal("unexpected search branch")
			}
			workspace, value := product.args[pos], product.args[pos+1].(string)
			pos += 2
			if !strings.Contains(hit, "MATCH(s.content)") || !strings.HasPrefix(value, `"`) {
				add(hit, workspace, value) // LIKE or a required multi-part phrase
				continue
			}
			for _, phrase := range strings.Split(value[1:len(value)-1], `" "`) {
				add(hit, workspace, `"`+phrase+`"`)
			}
		}
	}
	args = append(args, product.args[end+len(visible):]...)
	old := before + strings.Join(branches, " UNION ") + after
	if pos != end || len(branches) < 2 || nargs(old) != len(args) {
		t.Fatal("unexpected per-term argument count")
	}
	return candidateStatement{db.rebind(old), args}
}

func candidateHandlers(ctx context.Context, conn *sql.Conn) (map[string]int64, error) {
	rows, err := conn.QueryContext(ctx, "SHOW SESSION STATUS LIKE 'Handler_read_%'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[string]int64{}
	for rows.Next() {
		var name string
		var count int64
		if err := rows.Scan(&name, &count); err != nil {
			return nil, err
		}
		values[name] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, ok := values["Handler_read_key"]; !ok {
		return nil, fmt.Errorf("missing session read counters")
	}
	return values, nil
}

// Take deltas on the very same connection as each warmup query.
func candidateHandlerWork(samples []candidateSample) string {
	means := map[string]float64{}
	var total float64
	for _, sample := range samples {
		for name, delta := range sample.handlers {
			mean := float64(delta) / float64(len(samples))
			means[name] += mean
			total += mean
		}
	}
	return fmt.Sprintf("rows_examined=%.2f unit=handler_reads handlers=%v", total, means)
}

type candidatePlan struct {
	Relation  string  `json:"Relation Name"`
	Rows      float64 `json:"Actual Rows"`
	Filtered  float64 `json:"Rows Removed by Filter"`
	Rechecked float64 `json:"Rows Removed by Index Recheck"`
	Loops     float64 `json:"Actual Loops"`
	Hits      int64   `json:"Shared Hit Blocks"`
	Reads     int64   `json:"Shared Read Blocks"`
	Plans     []candidatePlan
}

// PostgreSQL reports per-loop means. Count tuples at base relations,
// excluding intermediate join/aggregate rows and bitmap index entries.
func (p candidatePlan) examined() float64 {
	var n float64
	if p.Relation != "" {
		n = (p.Rows + p.Filtered + p.Rechecked) * p.Loops
	}
	for _, child := range p.Plans {
		n += child.examined()
	}
	return n
}

func candidateWork(t *testing.T, ctx context.Context, db scaleDB, s candidateStatement) string {
	t.Helper()
	switch db.driver {
	case "postgres":
		var raw []byte
		personalCheck(t, db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+s.query, s.args...).Scan(&raw))
		var plans []struct{ Plan candidatePlan }
		personalCheck(t, json.Unmarshal(raw, &plans))
		p := plans[0].Plan
		return fmt.Sprintf("rows_examined=%.0f unit=base_tuples shared_hits=%d shared_reads=%d", p.examined(), p.Hits, p.Reads)
	default:
		// The SQLite driver has no per-loop scan status. Count logical
		// document rows (FTS rowid hits or the workspace for LIKE) and
		// the IDs entering each visibility join after any UNION.
		const start = "SELECT hit.issue_id FROM ("
		const end = ") hit JOIN issue_records vis"
		var documents, probes int64
		rest, args := s.query, s.args
		for {
			prefix, body, ok := strings.Cut(rest, start)
			if !ok {
				break
			}
			args = args[strings.Count(prefix, "?"):]
			hits, tail, ok := strings.Cut(body, end)
			if !ok {
				t.Fatal("missing SQLite visibility join")
			}
			n := strings.Count(hits, "?")
			var count int64
			personalCheck(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+hits+")", args[:n]...).Scan(&count))
			probes += count
			binds := args[:n]
			for _, branch := range strings.Split(hits, " UNION ") {
				var rows int64
				if strings.Contains(branch, "issue_search_fts MATCH") {
					personalCheck(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+branch+")", binds[:2]...).Scan(&rows))
				} else if strings.Contains(branch, "LOWER(s.content) LIKE") {
					personalCheck(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_search_documents WHERE workspace_key=?", binds[0]).Scan(&rows))
				} else {
					t.Fatal("unknown SQLite search branch")
				}
				documents += rows
				binds = binds[2:]
			}
			rest, args = tail, args[n:]
		}
		return fmt.Sprintf("rows_examined=%d unit=logical_document_rows visibility_input_ids=%d", documents, probes)
	}
}
