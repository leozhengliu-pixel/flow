"""Run the private warm document-save comparison in one Fedora job per database."""
import argparse
import json
import math
from pathlib import Path
import re
import statistics
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]
# The save limits and passing control samples belong to this revision.
MAIN = "00c76961e"
TEST = "TestScaleLegacyCollaborativeDocumentSaveBudget"
ORDER = ("main", "new", "new", "main")
LIMITS = (1.05, 1.08, 1.05, 1.08)
COLUMNS = ("search", "versions", "metadata", "otherSQL", "driverCommit", "begin",
           "turn", "retry", "commitRows", "searches", "path", "save")


def replace(s, old, new):
    if s.count(old) != 1:
        raise ValueError(f"expected one occurrence of {old!r}")
    return s.replace(old, new)


PROBE = r'''
package store

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
)

type pairProbeKey struct{}
type PairProbe struct {
	Steps   [11]atomic.Int64
	mu      sync.Mutex
	indexed []int64
}

func (p *PairProbe) Sample(elapsed time.Duration) []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	row := make([]int64, 12, 12+len(p.indexed))
	for i := range p.Steps {
		row[i] = p.Steps[i].Load()
	}
	row[11] = elapsed.Nanoseconds()
	return append(row, p.indexed...)
}

func WithPairProbe(ctx context.Context, p *PairProbe) context.Context {
	return context.WithValue(ctx, pairProbeKey{}, p)
}

func pairStep(ctx context.Context, i int) func() {
	p, _ := ctx.Value(pairProbeKey{}).(*PairProbe)
	if p == nil {
		return func() {}
	}
	if i == 0 {
		p.Steps[9].Add(1)
	}
	start := time.Now()
	return func() { p.Steps[i].Add(time.Since(start).Nanoseconds()) }
}

func pairSQL(ctx context.Context, q string) func() {
	i := 3
	switch {
	case strings.HasPrefix(q, "WITH candidates AS MATERIALIZED") && strings.Contains(q, "flow_project_resource_keys_v1"):
		p, _ := ctx.Value(pairProbeKey{}).(*PairProbe)
		if p == nil {
			return func() {}
		}
		start := time.Now()
		return func() {
			ns := time.Since(start).Nanoseconds()
			p.Steps[0].Add(ns)
			p.mu.Lock()
			p.indexed = append(p.indexed, ns)
			p.mu.Unlock()
		}
	case strings.Contains(q, "SELECT p.record_key") && strings.Contains(q, "FROM workspace_metadata_records p") && strings.Contains(q, "p.field='projects'"):
		i = 0
	case strings.Contains(q, "record_versions"):
		i = 1
	case strings.Contains(q, "workspace_metadata_records"):
		i = 2
	}
	return pairStep(ctx, i)
}

// Both binaries reuse the private fixture database. Start each reference
// run without project link index maintenance, before seeding or timing.
func PairDropProjectIndexes(ctx context.Context, config DatabaseConfig) error {
	db, err := openDatabasePool("pgx", config.URL)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `DO $$
	DECLARE idx record;
	BEGIN
		FOR idx IN SELECT n.nspname,c.relname FROM pg_catalog.pg_index i
			JOIN pg_catalog.pg_class c ON c.oid=i.indexrelid
			JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
			JOIN pg_catalog.pg_am am ON am.oid=c.relam
			WHERE i.indrelid=to_regclass('workspace_metadata_records') AND am.amname='gin'
				AND c.relname ~ '^project_resource_gin(_v1(_[0-9]+)?)?$'
		LOOP
			EXECUTE format('DROP INDEX %I.%I',idx.nspname,idx.relname);
		END LOOP;
	END $$`)
	return err
}

// Read the stored resource after the writers finish, outside all timings.
func (s *SQLiteStore) PairStoredLink(ctx context.Context, workspace, doc, title string) bool {
	var raw []byte
	var project domain.Project
	err := s.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, "seed-project-0").Scan(&raw)
	return err == nil && json.Unmarshal(raw, &project) == nil && len(project.Resources) == 1 &&
		project.Resources[0].ID == doc && project.Resources[0].Title == title
}

// Record only a successful optimistic commit. Check the actual projects in
// the callback inputs and the project changes committed with this document.
func pairPath(ctx context.Context, e *residentDocumentEdit, expected bool) {
	p, _ := ctx.Value(pairProbeKey{}).(*PairProbe)
	if p == nil {
		return
	}
	if !expected || !e.optimistic || len(e.data.Documents) != 1 {
		panic("unexpected editor path")
	}
	doc := e.data.Documents[0]
	linked := doc.ID == "seed-doc-2997"
	if (linked && (len(e.base.projects) != 1 || e.base.projects[0].value.ID != "seed-project-0")) ||
		(!linked && len(e.base.projects) != 0) {
		panic("unexpected project inputs")
	}
	if linked {
		rows := e.data.Projects[0].Resources
		if len(rows) != 1 || rows[0].ID != doc.ID || rows[0].Title != doc.Title {
			panic("stale link")
		}
	}
	writes := 0
	for _, change := range e.changes {
		if change.field != "projects" {
			continue
		}
		writes++
		rows := change.after.(domain.Project).Resources
		if !linked || change.id != "seed-project-0" || len(rows) != 1 || rows[0].ID != doc.ID || rows[0].Title != doc.Title {
			panic("unexpected saved resource")
		}
	}
	if writes > 1 || !p.Steps[10].CompareAndSwap(0, int64(1+writes)) {
		panic("repeated save")
	}
}
'''

# Each arm runs in its own test process. Use the same startup and worker
# checks as the reference, without the branch's global comparison callback.
EXTRA_START = '''\tfinishAggregateRefs := checkAggregateRefsDuringTests()
\tif err := seedSharedTestDatabase(); err != nil {
\t\tfmt.Fprintln(os.Stderr, "seed the shared test database:", err)
\t\tos.Exit(1)
\t}
'''


def instrument(api, reference, db):
    server, store = api / "cmd/server", api / "internal/store"
    startup = server / "review_sync_test.go"
    s = startup.read_text()
    if not reference:
        s = replace(s, EXTRA_START, "")
        s = replace(s, "\tcode = max(code, finishAggregateRefs())\n", "")
        startup.write_text(s)
    # Isolate the two fixture API changes from the common setup. The
    # adapter is only used during fixture construction, before timing.
    fixture = store / "document_budget_fixture.go"
    seed = fixture.read_text()
    call = ("s.installResidentPolicy(workspace, policy, stamp, head, cost, candidate)" if reference else
            "s.swapResidentPolicy(workspace, policy, stamp, head, cost, false, true, nil, candidate)")
    remember = "rememberColdPublication" if reference else "rememberInstalledPublication"
    seed = replace(seed, call, "installPairFixture(s, workspace, policy, stamp, head, cost, candidate)")
    seed = replace(seed, remember + "(coldLabelCacheKey", "rememberPairFixture(coldLabelCacheKey")
    fixture.write_text(seed)
    (store / "document_save_pair_setup.go").write_text(f"""
package store
import "flow/api/internal/domain"
var rememberPairFixture = {remember}
func installPairFixture(s *SQLiteStore, workspace string, policy domain.Bootstrap, stamp copyStamp, head int64, cost int, candidate *metadataLogicalSource) error {{
    return {call}
}}
""")
    (store / "document_save_pair_probe.go").write_text(PROBE)
    for name in ("database", "critical_reads", "presence_read_timing"):
        file = store / (name + ".go")
        s = file.read_text()
        anchor = "observeSQLStatement(ctx, query"
        if s.count(anchor) != (6 if name == "database" else 1):
            raise ValueError(f"missing SQL hook in {file}")
        s = s.replace(anchor, "defer pairSQL(ctx,query)()\n" + anchor)
        if name == "database":
            for anchor, group in (("err = tx.Tx.Commit()", 4), ("timing := telemetry.Begin(ctx, telemetry.SQLBegin)", 5)):
                end = anchor if group == 4 else anchor + s.split(anchor)[1].split("timing.End()")[0] + "timing.End()"
                s = replace(s, end, f"stopPair:=pairStep({'tx.ctx' if group == 4 else 'ctx'},{group})\n{end}\nstopPair()")
        file.write_text(s)
    file = store / "resident_document_write.go"
    s = file.read_text()
    turn = "release, err := s.db.documentSaves.lockContext(wait, workspace)"
    if reference:
        s = replace(s, turn, "turnEnd:=pairStep(ctx,6)\n" + turn + "\nturnEnd()")
    elif turn in s:
        raise ValueError("unexpected turn in candidate")
    s = replace(s, "if err := concurrentWriteBackoff(ctx, attempt); err != nil {",
                "stop:=pairStep(ctx,7)\nretryErr:=concurrentWriteBackoff(ctx,attempt)\nstop()\nif err:=retryErr;err!=nil{")
    anchor = "func (e *residentDocumentEdit) commitRows(ctx context.Context, outcome *residentWriteOutcome, retryDeadline bool) (err error) {"
    s = replace(s, anchor, anchor + "\ndefer pairStep(ctx,8)()")
    anchor = "return e.commitEditorSave(ctx, tx, baseStamp, outcome)"
    expected = ("e.stored != nil && e.base.projectIndex != nil && "
                "len(e.base.projectIndex.resources[e.base.selectedID]) == len(e.base.projects)" if reference else
                "e.saveFence != nil && e.saveFence.create == nil && "
                "len(e.saveFence.reverse) == len(e.base.projects) && "
                "(len(e.saveFence.reverse)==0 || e.saveFence.reverse[0]==\"seed-project-0\")")
    s = replace(s, anchor, f"""err = e.commitEditorSave(ctx, tx, baseStamp, outcome)
        if err==nil && outcome.written {{pairPath(ctx,e,{expected})}}
        return err""")
    file.write_text(s)
    file = server / "document_save_budget_test.go"
    s = file.read_text()
    # Both arms construct the same server. Keep the branch's post-run
    # catch-up assertion in its own file, outside the measured fixture.
    if reference:
        s = replace(s, "handler := (&scaleDatabase{repo: repo, key: key, users: []domain.User{user}}).handler(t, true)",
                    "service := &server{store: repo, uploadPath: t.TempDir()}\n\thandler := (&scaleDatabase{repo: repo, key: key, users: []domain.User{user}}).handlerFor(t, service, true)")
        s = replace(s, "if after-made != writers*saves", "checkDocumentSaveBudgetIdle(t, service, key)\n\tif after-made != writers*saves")
        idle = 'package main\nimport "testing"\nfunc checkDocumentSaveBudgetIdle(*testing.T,*server,string) {}\n'
    else:
        s = replace(s, '\t"testing/synctest"\n', "")
        checks = s[s.index("func checkDocumentSaveBudgetIdle("):s.index("func " + TEST)]
        idle = 'package main\nimport ("testing"; "testing/synctest")\n' + checks
        s = replace(s, checks, "")
    idle += "\nconst pairReference = " + ("true" if reference else "false") + "\n"
    (server / "document_save_pair_idle_test.go").write_text(idle)
    config = "config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)"
    s = replace(s, config, config + '\nif config.Driver != "' + db + '" { t.Fatal("unexpected database") }')
    opening = "legacy, err := store.OpenDatabase(config)"
    s = replace(s, opening, """if pairReference && config.Driver == "postgres" {
        if err := store.PairDropProjectIndexes(t.Context(), config); err != nil { t.Fatal(err) }
    }
    """ + opening)
    s = replace(s, "3, 8, 3000", "3, 25, 3000")
    s = replace(s, "start := make(chan struct{})", """
    var samples [writers][saves][]int64
    var first [writers+1]chan struct{}
    for i:=range first { first[i]=make(chan struct{}) }
    close(first[0])
    warm := t.Name() != "TestDocumentSavePairCold"
    start := make(chan struct{})""")
    s = replace(s, "var version int64", """var version int64
        signaled:=false
        defer func(){if warm && !signaled { close(first[writer+1]) }}()""")
    s = replace(s, "for n := range saves {", """for n := range saves {
        if warm {
            if n==0 { <-first[writer] } else { <-first[writers] }
        }""")
    s = replace(s, "if n == saves-1 {", "if (n+1)%8 == 0 {")
    s = replace(s, '"Saved by writer %d", writer', '"Saved by writer %d at %d", writer,n')
    s = replace(s, "began := time.Now()", """p:=new(store.PairProbe)
        r=r.WithContext(store.WithPairProbe(r.Context(),p))
        began := time.Now()""")
    # The reference may refuse a save that ran out of time (503). Nothing is
    # stored then, so it saves again. Only the accepted attempt is timed.
    s = replace(s, "elapsed := time.Since(began)", """elapsed := time.Since(began)
        for again:=0; again<8 && w.Code==http.StatusServiceUnavailable && pairReference; again++ {
            refused.Add(1)
            p=new(store.PairProbe)
            r=httptest.NewRequestWithContext(store.WithPairProbe(t.Context(),p), http.MethodPatch, "/api/documents/"+id, bytes.NewReader(raw))
            r.Header.Set("Content-Type", "application/json")
            w=httptest.NewRecorder()
            began=time.Now()
            handler.ServeHTTP(w, r)
            elapsed=time.Since(began)
        }
        if warm && n==0 {close(first[writer+1]);signaled=true}
        samples[writer][n]=p.Sample(elapsed)
        want:=int64(1)
        if writer==0 && (n+1)%8==0 {want++}
        if p.Steps[10].Load()!=want || p.Steps[8].Load()<=0 || p.Steps[4].Load()<=0 || w.Code!=http.StatusOK {
            results <- sample{elapsed, fmt.Sprintf("writer %d save %d path %d status %d",writer,n,p.Steps[10].Load(),w.Code)}
            return
        }""")
    s = replace(s, "var wg sync.WaitGroup", """var refused atomic.Int64
    defer func(){ fmt.Printf("PAIR_REFUSED %d\\n",refused.Load()) }()
    defer func(){
        raw,_:=json.Marshal(samples)
        fmt.Printf("PAIR_SAMPLES %s\\n",raw)
    }()
    var wg sync.WaitGroup""")
    # A background refresh may still hold work after the last save. Wait for
    # it in both arms, after all timings. A leak still fails the check.
    s = replace(s, "if after-made != writers*saves || locks.Load() != 0", """for range 500 {
        if repo.MetadataWorkUsedForTesting() == 0 { break }
        time.Sleep(10*time.Millisecond)
    }
    if after-made != writers*saves || locks.Load() != 0""")
    s = replace(s, "updated.Content != content", "updated.ID != id || updated.Content != content")
    s = replace(s, "close(results)", """close(results)
    if !repo.PairStoredLink(t.Context(),key,ids[0],"Saved by writer 0 at 23") {
        t.Error("unexpected stored document link")
    }""")
    file.write_text(s + "\nfunc TestDocumentSavePairCold(t *testing.T) { " + TEST + "(t) }\n")


def hooks(api):
    server = api / "cmd/server"
    files = ["cmd/server/document_save_pairs_test.go", "internal/store/document_budget_fixture.go",
             "cmd/server/background_test.go", "cmd/server/document_save_budget_test.go",
             "cmd/server/http_allocation_database_fixture_test.go", "internal/store/document_save_pair_probe.go"]
    found = {name: (api / name).read_bytes() for name in files}
    for file in server.glob("*_test.go"):
        source = file.read_bytes()
        for entry in re.findall(rb"^func (?:TestMain|init)\(.*?^\}", source, re.M | re.S):
            found[file.name] = found.get(file.name, b"") + entry
    if "review_sync_test.go" not in found:
        raise ValueError("missing TestMain")
    return found


# The runner returns only the tail of a successful job. Send one compact
# line after both binaries finish. The caller persists it before judging.
DRIVER = r'''
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestDocumentSavePairs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 1800*time.Second)
	defer cancel()
	dir := t.TempDir()
	roots := []string{"../..", "../../testdata/pair-new"}
	// The runner already built the main test binary that is running this test.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bins := []string{self, filepath.Join(dir, "new.test")}
	build := exec.CommandContext(ctx, "go", "test", "-p", "1", "-c", "-o", bins[1], "./cmd/server")
	build.Dir = roots[1]
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	var samples []json.RawMessage
	var refused [2]int
	run := func(i int, cold bool) {
		args := []string{"-test.run=^TestScaleLegacyCollaborativeDocumentSaveBudget$", "-test.v"}
		if cold {
			args[0] = "-test.run=^TestDocumentSavePairCold$"
		}
		cmd := exec.CommandContext(ctx, bins[i], args...)
		cmd.Dir = filepath.Join(roots[i], "cmd/server")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("arm %d run %d: %v\n%s", i, len(samples), err, out)
		}
		before := len(samples)
		for _, line := range bytes.Split(out, []byte("\n")) {
			if raw, ok := bytes.CutPrefix(line, []byte("PAIR_SAMPLES ")); ok && json.Valid(raw) {
				samples = append(samples, raw)
			}
			if n, ok := bytes.CutPrefix(line, []byte("PAIR_REFUSED ")); ok {
				count, _ := strconv.Atoi(string(n))
				refused[i] += count
			}
		}
		if len(samples) != before+1 {
			t.Fatal("missing or repeated sample set")
		}
	}
	for range 6 {
		for _, i := range []int{0, 1, 1, 0} {
			run(i, false)
		}
	}
	run(0, true)
	run(1, true)
	raw, err := json.Marshal(samples)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("refused saves main=%d new=%d\n", refused[0], refused[1])
	fmt.Printf("SAVE_PAIRS %s\n", raw)
}
'''


def unpack(api, rev):
    api.mkdir(parents=True, exist_ok=True)
    with subprocess.Popen(["git", "archive", rev, "api"], cwd=ROOT, stdout=subprocess.PIPE) as archive:
        subprocess.run(["tar", "-xf", "-", "--strip-components=1", "-C", api],
                       stdin=archive.stdout, check=True)
        if archive.wait():
            raise RuntimeError("archive failed")


def stage(tree, revision, db):
    for name, rev in (("main", MAIN), ("new", revision)):
        api = tree / "api" if name == "main" else tree / "api/testdata/pair-new"
        unpack(api, rev)
        instrument(api, rev == MAIN, db)
        (api / "cmd/server/document_save_pairs_test.go").write_text(DRIVER)
        current = hooks(api)
        if name == "main":
            common = current
        elif current != common:
            raise ValueError("different test hooks: " + ", ".join(sorted(
                k for k in common.keys() | current.keys() if common.get(k) != current.get(k))))


def percentiles(xs):
    return statistics.median(xs), sorted(xs)[math.ceil(0.95 * len(xs)) - 1]


def report(samples, control, db):
    if len(samples) != 26:
        raise ValueError("incomplete run")
    indexed = []
    ratios = []
    retained = {"main": [], "new": []}
    passed = True
    for run, writers in enumerate(samples):
        cold = run >= 24
        arm = ("main", "new")[run - 24] if cold else ORDER[run % 4]
        if len(writers) != 3 or any(len(w) != 25 for w in writers):
            raise ValueError("incomplete writer")
        for i, writer in enumerate(writers):
            for n, row in enumerate(writer):
                title = i == 0 and (n+1) % 8 == 0
                if len(row) < len(COLUMNS):
                    raise ValueError("incomplete sample")
                if db == "postgres" and arm == "new" and not control:
                    durations = row[len(COLUMNS):]
                    indexed.extend(durations)
                    passed &= row[9] == 0 and sum(durations) == row[0]
                elif len(row) != len(COLUMNS):
                    raise ValueError("unexpected indexed lookup")
                if (min(row[4], row[8], row[11]) <= 0 or
                        row[10] != 1 + title or (row[6] > 0) != (arm == "main" or control)):
                    raise ValueError(f"unexpected path at run {run} writer {i} save {n}")
        if cold:
            searches = [sum(x[9] + len(x) - len(COLUMNS) for x in writer) for writer in writers]
            print(arm, "cold searches per writer", searches)
            passed &= max(searches) <= 1
            continue
        rows = [r for w in writers for r in w[5:]]
        retained[arm].extend(rows)
        metrics = (*percentiles([r[11] for r in rows]), *percentiles([r[6]+r[8] for r in rows]),
                   *percentiles([r[8] for r in rows]))
        if run % 4 == 0:
            group = []
        group.append(metrics)
        if run % 4 == 3:
            ratio = [math.sqrt(b*c/(a*d)) for a, b, c, d in zip(*group)]
            ratios.append(ratio)
            print("group", run//4+1, "ratios", *(round(r, 5) for r in ratio))
    print("SQL wrapper times exclude row iteration. commitRows overlaps SQL and handler time.")
    for arm, rows in retained.items():
        full = sum(r[9] for r in rows)
        lookups = sum(len(r) - len(COLUMNS) for r in rows)
        print(arm, "full searches", full, "indexed lookups", lookups, "of", len(rows))
        passed &= (full + lookups)*100 <= len(rows)*5
        later = [r for i, r in enumerate(rows) if i % 20 >= 3]
        means = [statistics.mean(col)/1e6 for col in zip(*later)]
        print(arm, "saves 9-25 mean ms", dict(zip((*COLUMNS[:9], "handlerRemainder", "save"),
              (*means[:9], means[11]-sum(means[:8]), means[11]))))
        rows.sort(key=lambda r: r[11])
        print("ms", *COLUMNS[:9], "handlerRemainder save")
        for name, part in (("median pair", rows[359:361]), ("slowest five", rows[-5:])):
            means = [statistics.mean(col)/1e6 for col in zip(*part)]
            print(arm, name, *(round(x, 3) for x in (*means[:9], means[11]-sum(means[:8]), means[11])))
    if db == "postgres" and not control:
        p95 = percentiles(indexed)[1] if indexed else math.inf
        print("indexed lookups (including cold)", len(indexed), "p95 ms", p95/1e6)
        passed &= p95 <= 5_000_000
    final = [statistics.geometric_mean(col) for col in zip(*ratios)]
    print("save p50/p95, turn+commitRows p50/p95, commitRows p50/p95 (diagnostic)")
    print("geometric means", *(round(r, 5) for r in final))
    passed &= all(x <= limit for x, limit in zip(final, LIMITS))
    print("MET" if passed else "MISSED")
    return passed


# The edit comparison uses a single candidate binary and the save fixture.
# Switch the physical index only between windows, outside all timings.
EDIT_SETUP = r'''
func (s *SQLiteStore) PairProjectIndex(ctx context.Context, config DatabaseConfig, on bool) error {
	return s.WithStartupLock(ctx, "project edit comparison", func(ctx context.Context) error {
		if on {
			attempt, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			query, err := s.installProjectLinkIndex(attempt)
			if err != nil {
				return err
			}
			if query == "" {
				return errors.New("project link index did not verify")
			}
		} else if err := PairDropProjectIndexes(ctx, config); err != nil {
			return err
		}
		var count int
		err := s.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_index i
			JOIN pg_catalog.pg_class c ON c.oid=i.indexrelid
			WHERE i.indrelid='workspace_metadata_records'::regclass
			AND c.relname ~ '^project_resource_gin(_v1(_[0-9]+)?)?$'`).Scan(&count)
		if err != nil {
			return err
		}
		if on && count != 1 || !on && count != 0 {
			return errors.New("unexpected project link index state")
		}
		return nil
	})
}
'''

EDIT_BODY = r'''
	var samples [4][100][]int64
	for window, on := range []bool{false, true, true, false} {
		checkDocumentSaveBudgetIdle(t, service, key)
		if err := repo.PairProjectIndex(t.Context(), config, on); err != nil {
			t.Fatal(err)
		}
		// Warm each route once. Every measured PATCH changes a value.
		for n := range 104 {
			id := projects[n%2].ID
			field := []string{"name", "summary"}[n%4/2]
			value := fmt.Sprintf("Edit %d %02d", n%2, n/4)
			raw, _ := json.Marshal(map[string]string{field: value})
			p := new(store.PairProbe)
			ctx := store.WithPairProbe(t.Context(), p)
			r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/projects/"+id, bytes.NewReader(raw))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			began := time.Now()
			handler.ServeHTTP(w, r)
			elapsed := time.Since(began)
			var got domain.Project
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != id ||
				field == "name" && got.Name != value || field == "summary" && got.Summary != value ||
				len(got.Resources) != 1-n%2 || n%2 == 0 && got.Resources[0].ID != ids[0] {
				t.Fatalf("window %d edit %d %s %s status %d", window, n, id, field, w.Code)
			}
			if n >= 4 {
				samples[window][n-4] = p.Sample(elapsed)
			}
		}
		if !repo.PairStoredLink(t.Context(), key, ids[0], "Legacy") {
			t.Fatal("unexpected stored project resource")
		}
	}
	checkDocumentSaveBudgetIdle(t, service, key)
	raw, err := json.Marshal(samples)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("SAVE_PAIRS %s\n", raw)
}
'''


def stage_edits(tree, revision):
    api = tree / "api"
    unpack(api, revision)
    instrument(api, False, "postgres")
    probe = api / "internal/store/document_save_pair_probe.go"
    probe.write_text(replace(PROBE, '"encoding/json"', '"encoding/json"\n\t"errors"') + EDIT_SETUP)
    fixture = api / "cmd/server/document_save_budget_test.go"
    s = fixture.read_text()
    setup = s[s.index("func " + TEST):s.index("made, reasonsBefore := scaleResidentStats()")]
    fixture.write_text(s + "\n" + replace(setup, TEST, "TestProjectEditPairs") + EDIT_BODY)


EDIT_ORDER = ("off", "on", "on", "off")
EDIT_CASES = ("linked title", "unlinked title", "linked summary", "unlinked summary")


def report_edits(samples):
    if (len(samples) != 4 or any(len(window) != 100 for window in samples) or
            any(len(r) != len(COLUMNS) or r[11] <= 0 for w in samples for r in w)):
        raise ValueError("incomplete project edit comparison")
    windows = [statistics.mean(r[11] for r in w) for w in samples]
    print("project edit windows ms", *zip(EDIT_ORDER, [x/1e6 for x in windows]))
    for arm in ("off", "on"):
        rows = [r for name, w in zip(EDIT_ORDER, samples) if name == arm for r in w]
        means = [statistics.mean(col)/1e6 for col in zip(*rows)]
        print(arm, len(rows), "edits mean ms", dict(zip((*COLUMNS[:6], "handlerRemainder", "edit"),
              (*means[:6], means[11]-sum(means[:6]), means[11]))))
        for i, case in enumerate(EDIT_CASES):
            times = [r[11]/1e6 for r in rows[i::4]]
            print(arm, case, len(times), "mean p50 p95 ms", statistics.mean(times), *percentiles(times))
    off, on = (windows[0]+windows[3])/2, (windows[1]+windows[2])/2
    spread = abs(windows[0]-windows[3])
    print("mean increase ms", (on-off)/1e6, "off-window difference ms", spread/1e6)
    print("MET" if on <= off+spread else "MISSED")
    return on <= off+spread


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("runner", type=Path)
    parser.add_argument("db", choices=("mysql", "postgres"))
    parser.add_argument("output", type=Path)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--control", action="store_true", help="build main in both arms")
    mode.add_argument("--baseline", type=Path, help="passing control sample file for this database")
    mode.add_argument("--project-edits", action="store_true", help="compare project PATCH requests with and without the index")
    args = parser.parse_args()
    if args.project_edits and args.db != "postgres":
        parser.error("project edit comparison requires PostgreSQL")
    if Path.cwd().resolve() != ROOT or args.runner.name != "private-fed.sh":
        parser.error("run at checkout root with the private Fedora runner")
    if args.output.exists():
        parser.error("choose a new sample file")
    if args.baseline:
        control = json.loads(args.baseline.read_text())
        if (control["database"] != args.db or control["main"] != MAIN or control["new"] != MAIN or
                tuple(control["columns"]) != COLUMNS or not report(control["samples"], True, args.db)):
            parser.error("a passing main/main run on this database is required")
    revision = MAIN if args.control else subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    with tempfile.TemporaryDirectory(dir=ROOT, prefix=".save-pairs-") as tmp:
        tree = Path(tmp) / "lr-document-save-pairs"
        if args.project_edits:
            stage_edits(tree, revision)
        else:
            stage(tree, revision, args.db)
        data = None
        with subprocess.Popen(["bash", args.runner.resolve(), tree, args.db, "./cmd/server",
                               "^TestProjectEditPairs$" if args.project_edits else "^TestDocumentSavePairs$"], stdout=subprocess.PIPE, text=True) as proc:
            for line in proc.stdout:
                if "SAVE_PAIRS " in line:
                    data = json.loads(line.split("SAVE_PAIRS ", 1)[1])
                elif line.startswith(("job ", "sync ", "exit ", "elapsed ", "refused ", "--- FAIL")):
                    print(line.strip(), flush=True)
        if proc.returncode or data is None:
            raise RuntimeError("missing samples or failed budget, see the private job log")
    with args.output.open("x") as output:
        if args.project_edits:
            json.dump(dict(database=args.db, revision=revision, order=EDIT_ORDER, cases=EDIT_CASES,
                           columns=(*COLUMNS[:-1], "edit"), units="ns", warmups=4, samples=data), output)
            return int(not report_edits(data))
        json.dump(dict(database=args.db, main=MAIN, new=revision, columns=COLUMNS, rowSuffix="indexed lookup durations in ns", units="ns",
                       order=ORDER, warmGroups=6, coldOrder=["main", "new"], samples=data), output)
    return int(not report(data, args.control, args.db))


if __name__ == "__main__":
    raise SystemExit(main())
