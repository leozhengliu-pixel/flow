"""Run the private document edit comparison. Only the supplied runner runs Go."""
import argparse
import base64
import json
from pathlib import Path
import re
from statistics import median
import subprocess
import sys
import tempfile
import zlib

BASE = "bec025046ae21fda77189cf6d0525d7fde5252fc"
RED = "f3e7cd98ec4d76e85405c1fe5e64c9df3da703ef"
ROOT = Path(__file__).resolve().parents[2]
STORE = Path("api/internal/store")
RESIDENT = STORE / "resident_document_write.go"
SIZES = (0, 1, 5, 200)

# In the disposable snapshot, each request selects one implementation for
# all attempts. The fixture, production deadline, pool and timers are shared.
PROBE = r'''
package store

import (
 "context"
 "strings"
 "sync/atomic"
 "time"
)

type noticeProbeKey struct{}
type NoticeProbe struct {
 Base bool
 Times [10]atomic.Int64
 Attempts, Count atomic.Int64
}

func WithNoticeProbe(ctx context.Context, p *NoticeProbe) context.Context {
 return context.WithValue(ctx,noticeProbeKey{},p)
}
func noticeProbe(ctx context.Context) *NoticeProbe {
 p,_:=ctx.Value(noticeProbeKey{}).(*NoticeProbe)
 return p
}
func noticeTimer(ctx context.Context,group int) func(){
 p:=noticeProbe(ctx)
 if p==nil{return func(){}}
 if group==9{p.Attempts.Add(1)}
 start:=time.Now()
 return func(){p.Times[group].Add(time.Since(start).Nanoseconds())}
}
func noticeSQL(ctx context.Context,q string)func(){
 p:=noticeProbe(ctx)
 if p==nil{return func(){}}
 p.Count.Add(1)
 group:=5
 switch{
 case strings.HasPrefix(q,"SELECT data,record_version FROM workspace_content_records"),
      strings.HasPrefix(q,"SELECT id,data,record_version FROM workspace_content_records"):
  group=0
 case strings.HasPrefix(q,contentRecordUpsertPrefix):group=1
 case strings.HasPrefix(q,"SELECT version,deleted FROM record_versions"):group=2
 case strings.HasPrefix(q,"DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=?"),
      strings.HasPrefix(q,"DELETE d FROM record_journal_dirty"):group=3
 case strings.HasPrefix(q,"SELECT workspace_key,field,record_key,source FROM record_journal_dirty"),
      strings.HasPrefix(q,"SELECT d.workspace_key,d.field,d.record_key,d.source,v.version"):group=4
 }
 return noticeTimer(ctx,group)
}
'''


def once(source, old, new, count=1):
    if source.count(old) != count:
        raise ValueError(f"Unexpected source for {old!r}")
    return source.replace(old, new)


def instrument(tree, fallback):
    old = subprocess.check_output(["git", "show", f"{BASE}:{RESIDENT}"], text=True)
    path = tree / RESIDENT
    source = path.read_text()
    for name in ("prepare", "commitRows", "lockEditorSave", "writeNotifications"):
        start = old.index("func (e *residentDocumentEdit) " + name + "(")
        body = old[start:old.index("\n}", start) + 2]
        for method in ("prepare", "commitRows", "lockEditorSave", "writeNotifications"):
            body = body.replace(") " + method + "(", ") base_" + method + "(")
            body = body.replace("e." + method + "(", "e.base_" + method + "(")
        source += "\n" + body + "\n"
    for call, args, ctx in (
        ("edit.prepare", "ctx, payload, mutate, webhookEnabled", "ctx"),
        ("e.commitRows", "commitCtx, outcome, retryDeadline", "commitCtx"),
    ):
        assign = "=" if call == "edit.prepare" else ":="
        line = f"err {assign} {call}({args})"
        baseline = call.replace(".", ".base_")
        switch = f"""var noticeErr error
        if p:=noticeProbe({ctx});p!=nil&&p.Base {{
           noticeErr={baseline}({args})
        }}else{{noticeErr={call}({args})}}
        err {assign} noticeErr"""
        if call == "e.commitRows":
            switch = "endCommit:=noticeTimer(ctx,9)\n" + switch + "\nendCommit()"
        source = once(source, line, switch)
    queue = "release, err := s.db.documentSaves.lockContext(wait, workspace)"
    source = once(source, queue, "endQueue:=noticeTimer(ctx,6)\n" + queue + "\nendQueue()")
    source = once(source, "if err := concurrentWriteBackoff(ctx, attempt); err != nil {",
                  """endBackoff:=noticeTimer(ctx,7)
                  backoffErr:=concurrentWriteBackoff(ctx,attempt)
                  endBackoff()
                  if err:=backoffErr;err!=nil{""")
    path.write_text(source)
    helper = tree / STORE / "notice_probe.go"
    helper.write_text(PROBE)
    changed = [path, helper]
    for file, count in (("database", 6), ("record_capture", 3), ("critical_reads", 1),
                        ("presence_read_timing", 1), ("write_lock_trace", 0)):
        path = tree / STORE / (file + ".go")
        source = path.read_text()
        if count:
            anchor = "observeSQLStatement(ctx, query"
            source = once(source, anchor, "defer noticeSQL(ctx,query)()\n" + anchor, count)
        if file == "database":
            # Capture SQL has its own wrappers. End the DML timer first.
            source = once(source, "defer noticeSQL(ctx,query)()\nobserveSQLStatement(ctx, query, args...)\n\ttiming :=",
                          "endWrite:=noticeSQL(ctx,query)\nobserveSQLStatement(ctx,query,args...)\ntiming :=")
            anchor = "timing.End()\n\tif err != nil {\n\t\trecordTransactionConflict(ctx, tx.dialect, err, false)"
            source = once(source, anchor, anchor.replace("timing.End()", "timing.End()\nendWrite()"))
        if file == "record_capture":
            anchor = "defer noticeSQL(ctx,query)()\nobserveSQLStatement(ctx, query)\n\t\tresult, err := tx.Tx.ExecContext(ctx, query, args...)"
            source = once(source, anchor, anchor.replace("defer noticeSQL(ctx,query)()", "endWrite:=noticeSQL(ctx,query)") + "\nendWrite()")
        if file == "write_lock_trace":
            anchor = "func (tx *sqlTx) measureWriteLock(ctx context.Context, lock func() error) error {"
            source = once(source, anchor, anchor + "\ndefer noticeTimer(ctx,8)()")
        path.write_text(source)
        changed.append(path)
    path = tree / "api/cmd/server/document_recipients_cost_test.go"
    path.write_text(pair_test(path.read_text(), fallback))
    subprocess.run(["gofmt", "-w", path, *changed], check=True)


def pair_test(source, fallback):
    def block(start, stop):
        pos = source.index(start)
        return source[pos:source.index(stop, pos)]

    source = once(source, "import (", 'import (\n"bytes"\n"compress/zlib"\n"encoding/base64"')
    setup = block("f := newInitiativeLinkFixture(t)", "var eventDocument string")
    setup = setup.replace("logs := captureServerLogs(t)", "captureServerLogs(t)")
    create = block("doc = authRequest", "\n\t\t})").replace("doc =", "doc :=")
    subscribe = block('path := "/api/documents/"', "for _, step :=")
    subscribe = once(subscribe, "d.SubscriberIDs = ids", "d.SubscriberIDs = ids[:n:n]")
    request = block("prepareDocumentSample(t, f)", "elapsed, statements :=")
    verify = block("recipients := map[string]bool{}", "if len(recipients) != people")
    # The runner returns the last five lines on success. The alternate runner
    # returns short log messages, so send the same JSON in numbered pieces.
    output = 't.Logf("NOTICE_DATA %s",raw)'
    if fallback:
        output = '''for i:=0;i<len(raw);i+=380 {
          t.Logf("NOTICE_PART %d %s",i,raw[i:min(i+380,len(raw))])
        }'''
    return source + '''
    func TestDocumentNoticePair(t *testing.T){
      manyTeams:=true
      var samples [][]int64
      var capture string
      t.Cleanup(func(){
        data,err:=json.Marshal([]any{capture,samples})
        if err!=nil{t.Fatal(err)}
        var buf bytes.Buffer
        writer:=zlib.NewWriter(&buf)
        if _,err=writer.Write(data);err!=nil{t.Fatal(err)}
        if err=writer.Close();err!=nil{t.Fatal(err)}
        raw:=base64.StdEncoding.EncodeToString(buf.Bytes())
        ''' + output + '''
      })
      ''' + setup + '''
      if reader.config.Driver!="mysql"{t.Fatal("MySQL required")}
      capture=f.repository.RecordJournalCapture()
      for _,n:=range []int{0,1,5,200}{
        for i:=range 40{
          ''' + create + "\n" + subscribe + '''
          step:=documentCostStep{"edit50",http.MethodPatch,path,`{"content":"Edited"}`,notificationDocumentChanges}
          ''' + request + '''
          p:=&store.NoticeProbe{Base:i%2==0}
          r=r.WithContext(store.WithNoticeProbe(t.Context(),p))
          var count atomic.Int64
          r=r.WithContext(store.WithSQLStatementObserver(r.Context(),func(string){count.Add(1)}))
          start:=time.Now()
          handler.ServeHTTP(w,r)
          elapsed:=time.Since(start)
          if p.Count.Load()!=count.Load(){t.Fatal("SQL timing coverage changed")}
          sample:=[]int64{int64(n),int64(i),int64(w.Code),count.Load(),elapsed.Nanoseconds(),p.Attempts.Load()}
          for j:=range p.Times{sample=append(sample,p.Times[j].Load())}
          samples=append(samples,sample)
          if w.Code!=http.StatusOK{continue}
          ''' + verify + '''
          if len(recipients)!=n{t.Fatalf("got %d recipients, want %d",len(recipients),n)}
          for _,id:=range ids[:n]{if !recipients[id]{t.Fatal("wrong recipient")}}
          if capture!=f.repository.RecordJournalCapture(){t.Fatal("capture mode changed")}
        }
      }
    }
    '''


def table(capture, samples, golden):
    if capture not in ("application", "triggers") or not samples or any(len(s) != 16 for s in samples):
        raise ValueError("Missing capture mode or incomplete samples")
    if [s[:2] for s in samples] != [[n, i] for n in SIZES for i in range(40)]:
        raise ValueError("Expected exactly 20 alternating pairs at each size")
    print(f"MySQL {capture}. Times in ms, medians across edits including retries. "
          "Locks overlap SQL. p95 is the 19th ordered handler time.")
    print("| Subscribers | Arm | Read | Write | Version | Delete | Page | Other SQL | Queue | Backoff | Locks | "
          "commitRows | Handler | p95 | SQL max | Attempts | 503 | Other errors | Checks |")
    print("|" + "---|" * 19)
    passed = True
    for n in SIZES:
        group = [s for s in samples if s[0] == n]
        base, new = group[::2], group[1::2]

        def p95(arm):
            return sorted(s[4] for s in arm)[18]

        def commit(arm):
            return median(s[15] for s in arm)

        checks = {
            "20 pairs": all(s[5] > 0 and s[15] > 0 for s in group),
            "HTTP": all(s[2] == 200 for s in new) and
                    all(s[2] == 200 or (n == 200 and s[2] == 503) for s in base),
            "golden": golden,
        }
        if n == 200:
            checks.update({"SQL ≤110": max(s[3] for s in new) <= 110,
                           "median ≤¼": commit(new) * 4 <= commit(base),
                           "zero 503": all(s[2] != 503 for s in new)})
        else:
            delta = max(b[3] - a[3] for a, b in zip(base, new))
            checks.update({f"extra SQL ≤0 (max {delta:+d})": delta <= 0,
                           "p95 ≤base+2": p95(new) <= p95(base) + 2_000_000})
        passed &= all(checks.values())
        for name, arm in (("base", base), ("new", new)):
            times = [median(s[k] for s in arm) for k in range(6, 16)]
            times.extend([median(s[4] for s in arm), p95(arm)])
            row = [n, name, *(f"{v / 1e6:.3f}" for v in times), max(s[3] for s in arm),
                   sum(s[5] for s in arm), sum(s[2] == 503 for s in arm),
                   sum(s[2] not in (200, 503) for s in arm)]
            row.append(", ".join(f"{key} {'met' if ok else 'missed'}"
                                 for key, ok in checks.items()) if name == "new" else "baseline")
            print("| " + " | ".join(map(str, row)) + " |")
    print("MET" if passed else "MISSED — WITHDRAWN")
    return 0 if passed else 1


def run(runner, tree, red):
    if red:
        return subprocess.call(["bash", runner, tree, "sqlite", "./internal/store",
                                "^TestDocumentNotice(Pages|Collision|Golden|Retry)$"])
    # The store suite compares the actual rows, versions, linked event,
    # journal, signals and unread count to the scalar writer on identical inputs.
    pattern = "^TestDocumentNotice(Golden|Pair)$"
    data, parts = "", {}
    with subprocess.Popen(["bash", runner, tree, "mysql", "both", pattern],
                          stdout=subprocess.PIPE, text=True) as proc:
        for line in proc.stdout:
            if "NOTICE_DATA " in line:
                data = line.split("NOTICE_DATA ", 1)[1]
            elif "NOTICE_PART " in line:
                offset, chunk = line.split("NOTICE_PART ", 1)[1].rstrip().split(" ", 1)
                parts[int(offset)] = chunk
            elif re.match(r"^(job |exit |top-level passes:|--- FAIL|sync )", line):
                print(line.rstrip(), file=sys.stderr, flush=True)
        status = proc.wait()
    if not data:
        data = "".join(parts[i] for i in sorted(parts))
    if not data:
        sys.exit("No paired results. Check the runner log. No acceptance decision.")
    decoded = zlib.decompress(base64.b64decode(data))
    return table(*json.loads(decoded), golden=status == 0)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("runner", type=Path)
    parser.add_argument("--red", action="store_true", help="Run the pre-fix SQLite regressions only")
    args = parser.parse_args()
    if Path.cwd().resolve() != ROOT or args.runner.name not in ("private-fed.sh", "private.sh"):
        parser.error("Run from this checkout root with the private runner path")
    revision = RED if args.red else subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    fallback = args.runner.name == "private.sh"
    if not args.red:
        paths = subprocess.check_output(["git", "diff", "--name-only", BASE, revision, "--", "api"], text=True)
        expected = {str(RESIDENT), str(STORE / "notification_state.go"), str(STORE / "document_notice_batch.go")}
        if {p for p in paths.splitlines() if not p.endswith("_test.go")} != expected:
            parser.error("Production sources differ beyond the document change")
        print(f"Base {BASE}, new {revision}", flush=True)
    with tempfile.TemporaryDirectory(dir=ROOT, prefix=".notice-run-") as folder:
        tree = Path(folder) / ("lr-notice-red" if args.red else "lr-notice-pair")
        if fallback:
            # The alternate runner needs the local object database and index.
            subprocess.run(["git", "clone", "-q", "--shared", "--no-checkout", ROOT, tree], check=True)
            subprocess.run(["git", "-C", tree, "read-tree", revision], check=True)
        else:
            subprocess.run(["git", "init", "-q", tree], check=True)
        with subprocess.Popen(["git", "archive", revision, "api", "scripts", "CHANGELOG.md"],
                              stdout=subprocess.PIPE) as archive:
            subprocess.run(["tar", "-xf", "-", "-C", tree], stdin=archive.stdout, check=True)
            if archive.wait():
                sys.exit("Could not prepare the private snapshot")
        if not args.red:
            instrument(tree, fallback)
        return run(args.runner.resolve(), tree, args.red)


if __name__ == "__main__":
    sys.exit(main())
