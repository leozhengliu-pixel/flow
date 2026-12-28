package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Replay the captured statement in its own slot and build the other form
// from the same terms. A checks each branch, C groups the phrase hits.
func candidateStatements(t *testing.T, db scaleDB, caller string, product candidateStatement) ([2]candidateStatement, string) {
	t.Helper()
	if db.driver == "sqlite" {
		if strings.Count(product.query, "issue_search_fts MATCH") != 1 {
			t.Fatalf("%s: expected one combined trigram search", caller)
		}
		return [2]candidateStatement{product, product}, "sqlite-fts"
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
	before, _, ok := strings.Cut(q, open)
	left, rest, joined := strings.Cut(q, join)
	teams, _, scoped := strings.Cut(rest, close)
	if !ok || !joined || !scoped || db.rebind(q) != product.query || nargs(q) != len(product.args) {
		t.Fatal("unexpected candidate statement")
	}
	visibility := join + teams + close
	visible := product.args[nargs(left) : nargs(left)+nargs(visibility)]
	if len(visible) != 28 {
		t.Fatal("expected workspace and 27 visible teams")
	}
	args := slices.Clone(product.args[:nargs(before)])
	var branches []string
	perTerm := db.driver == "mysql" && caller == "similar"
	var hits []string
	var hitArgs []any
	// A branch can already have its own visibility join inside the union.
	// Locate its binds in the original so those joins consume no term slots.
	for _, loc := range regexp.MustCompile(regexp.QuoteMeta(head)).FindAllStringIndex(q, -1) {
		pos := nargs(q[:loc[0]])
		body, _, ok := strings.Cut(q[loc[1]:], join)
		if !ok {
			t.Fatal("unscoped search branch")
		}
		body, _, _ = strings.Cut(body, " UNION ")
		if db.driver == "postgres" && strings.HasPrefix(body, "(") {
			body = strings.TrimSuffix(body[1:], ")")
		}
		for i, match := range strings.Split(body, " OR ") {
			if nargs(match) != 1 {
				t.Fatal("unexpected search predicate")
			}
			branches = append(branches, open+head+match+visibility)
			args = append(args, product.args[pos], product.args[pos+1+i])
			args = append(args, visible...)
			if perTerm {
				// Similar issues supply individual words, all full-text hits.
				hits = append(hits, head+match)
				hitArgs = append(hitArgs, product.args[pos], product.args[pos+1+i])
			}
		}
	}
	end := strings.LastIndex(q, close) + len(close)
	args = append(args, product.args[nargs(q[:end]):]...)
	old := before + strings.Join(branches, " UNION ") + q[end:]
	if len(branches) < 2 || nargs(old) != len(args) {
		t.Fatal("unexpected per-term argument count")
	}
	baseline := candidateStatement{db.rebind(old), args}
	if reflect.DeepEqual(product, baseline) != perTerm {
		t.Fatalf("%s %s: expected per-term visibility=%t", db.driver, caller, perTerm)
	}
	if perTerm {
		grouped := before + open + strings.Join(hits, " UNION ") + visibility + q[end:]
		binds := append(slices.Clone(product.args[:nargs(before)]), hitArgs...)
		binds = append(binds, visible...)
		binds = append(binds, product.args[nargs(q[:end]):]...)
		return [2]candidateStatement{product, {grouped, binds}}, "A-per-term"
	}
	return [2]candidateStatement{baseline, product}, "C-grouped"
}

// Count only base-table access iterators. MySQL reports rows per loop,
// rounded by the tree formatter. Materialized results are not base reads.
func candidateMySQLWork(t *testing.T, plan string) string {
	t.Helper()
	access := regexp.MustCompile(`(?i)(?:lookup|scan|search) on (p|child|s|vis|i|output)\b.*actual time=[^ ]+ rows=([0-9.eE+-]+) loops=([0-9.eE+-]+)`)
	byAlias := map[string]float64{}
	var total float64
	for _, m := range access.FindAllStringSubmatch(strings.ReplaceAll(plan, "`", ""), -1) {
		rows, err := strconv.ParseFloat(m[2], 64)
		personalCheck(t, err)
		loops, err := strconv.ParseFloat(m[3], 64)
		personalCheck(t, err)
		byAlias[m[1]] += rows * loops
		total += rows * loops
	}
	if _, ok := byAlias["s"]; !ok {
		t.Fatal("missing search document counts in MySQL execution plan")
	}
	return fmt.Sprintf("rows_examined=%.0f unit=base_iterator_rows by_alias=%v", total, byAlias)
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
	case "mysql":
		var plan string
		personalCheck(t, db.QueryRowContext(ctx, "EXPLAIN ANALYZE FORMAT=TREE "+s.query, s.args...).Scan(&plan))
		return candidateMySQLWork(t, plan)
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
		return fmt.Sprintf("rows_examined=unavailable logical_document_rows=%d visibility_input_ids=%d", documents, probes)
	}
}
