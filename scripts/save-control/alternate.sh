#!/usr/bin/env bash
set -euo pipefail
root=$(git rev-parse --show-toplevel)
tmp=$(mktemp -d)
cleanup() { python3 -c 'import shutil,sys;shutil.rmtree(sys.argv[1])' "$tmp"; }
trap cleanup EXIT
trap 'echo "failed stage at line $LINENO" >&2' ERR
db=${FLOW_TEST_DATABASE_DRIVER:-sqlite}
for side in be64b1105 3b5316660; do
  mkdir "$tmp/$side"
  git -C "$root" archive HEAD api |tar -x -C "$tmp/$side"
  cd "$tmp/$side"
  tree=cb561ba5955e3116f4d023ace512b521bb89589b
  if [ "$side" = be64b1105 ]; then
    git apply --unidiff-zero --whitespace=nowarn "$root/scripts/save-control/before.patch"
    tree=3b87fc2d1c7784c9dc09a6b8b7943c74d453d8ff
  fi
  git init -q
  git add -f api
  test "$(git write-tree --prefix=api/)" = "$tree"
  echo "SAVEPAIR verified $db $side $tree"
  cd api
  python3 - <<'PY'
from pathlib import Path
def insert(name,key,addition):
 p=Path("cmd/server")/name
 s=p.read_text()
 assert s.count(key)==1
 p.write_text(s.replace(key,key+"\n"+addition))
insert('document_save_budget_test.go','slices.Sort(timings)',r'''	fmt.Printf("SAVENS %v\n", durationsNS(timings))''')
insert('document_patch_budget_test.go','medians[index] = elapsed[samples/2]',r'''			if step == "project link" && size == 2000 {
				fmt.Printf("LINKNS %d %d\n", medians[index].Nanoseconds(), measurements[0].statements)
			}''')
with Path('cmd/server/document_save_budget_test.go').open('a') as out:
 out.write('''
func durationsNS(input []time.Duration) []int64 {
	result := make([]int64,len(input))
	for i,v := range input { result[i] = v.Nanoseconds() }
	return result
}
''')
PY
  python3 "$root/scripts/save-control/probe.py"
  go test -overlay="$tmp/$side/timing/overlay.json" -p 1 -c -o "$tmp/$side.bin" ./cmd/server
done
for pair in 1 2 3 4; do
  for side in be64b1105 3b5316660; do
    cd "$tmp/$side/api/cmd/server"
    log="$tmp/$pair.$side.log"
    echo "SAVEPAIR start $db $pair $side"
    if ! "$tmp/$side.bin" -test.timeout=35m -test.count=1 -test.v -test.run '^TestScale(LegacyCollaborativeDocumentSaveBudget|DocumentPatchHTTPBudget)$' > "$log" 2>&1; then
      grep -E '^ *--- FAIL: Test|^SAVENS |^LINKNS |^panic: test timed out' "$log" || true
      python3 - "$log" <<'FAILURES'
import re,sys
for line in open(sys.argv[1],errors='replace'):
 m=re.search(r'([a-z_0-9]+[.]go:\d+):',line)
 if not m: continue
 reasons=['context deadline exceeded','connection refused','connection reset','broken pipe','bad connection','connection closed','connection lost','invalid connection','packet','timed out','deadlock','unavailable','permission denied','EOF','no space left','out of memory','budget exceeded','too many connections','database is locked','lock wait timeout','SQLSTATE','timeout','access denied','unreachable','save failed','short write','dial tcp','error 1']
 print("FAILSITE",m[1],*[s for s in reasons if s.lower() in line.lower()])
FAILURES
      sed -n "s/^TIMED /SPLIT $db $pair $side /p" "$log"
      exit 1
    fi
    grep -E '^--- PASS: TestScale' "$log"
    python3 - "$log" "$db" "$pair" "$side" <<'PY'
import re,sys
s=open(sys.argv[1]).read()
v=re.findall(r'^SAVENS \[([0-9 ]+)\]',s,re.M)
m=re.findall(r'^LINKNS (\d+) (\d+)',s,re.M)
assert len(v)==len(m)==1 and len(v[0].split())==24
print("SAVEPAIR",*sys.argv[2:],*m[0],v[0])
a=re.findall(r'^TIMED (\d+) (\d+) \[([0-9 ]+)\]',s,re.M)
assert len(a)==24 and sorted([int(vals.split()[12]) for _,_,vals in a])==list(map(int,v[0].split()))
for writer,n,vals in a: print("SPLIT",*sys.argv[2:],writer,n,vals)
PY
  done
done
echo "SAVEPAIR complete $db"
