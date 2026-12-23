"""Runs on the Fedora builder inside a bench job: measure disposable copies of a closed template,
or (mode template) build the PostgreSQL template once. Never changes an existing template."""
import base64, fcntl, hashlib, json, os, pathlib, re, secrets, shutil, signal, socket, subprocess, sys, threading, time, http.client
from pathlib import Path

mode, db, label, repeats = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
job = Path(sys.argv[5]).resolve()
home = Path.home()
# BENCH_BUILD/BENCH_LR move the folders; BENCH_MYSQL_IMAGE runs MySQL in docker and BENCH_CI skips the shared-machine locks.
build = Path(os.environ.get('BENCH_BUILD') or home/'.flow-build')
lr = Path(os.environ.get('BENCH_LR') or home/'.flow-lr')
image = os.environ.get('BENCH_MYSQL_IMAGE')
ci = bool(os.environ.get('BENCH_CI'))
# BENCH_DIAG=1 (GitHub, MySQL): where the time goes. It slows the run, so never compare its latencies with an ordinary run.
diag = bool(os.environ.get('BENCH_DIAG')) and db == 'mysql' and bool(image)
# BENCH_DIAG=solo: one user, one operation at a time, so nothing queues. Statements, rows and CPU per request of each operation.
# Then 50 users with the ordinary mix. The base seeds the database: the ordinary template is in project split phase 5, which
# production cannot reach, and origin/main has neither that state nor the probes.
solo = diag and os.environ['BENCH_DIAG'] == 'solo'
assert job.parent == lr/'jobs', 'unexpected job folder'
binaries = job/'bin'
run_dir = job/'run'
results = job/'result'
templates = {'mysql': build/'medium-mysql84-split5-v1', 'postgres': build/'medium-pg17-split5-v1'}
template = templates[db]
my = build/'mysql84/usr'
pg = build/'pg17/usr/pgsql-17'
dbport = {'mysql': 25834, 'postgres': 25835}[db]
services, logs, threads = {}, {}, {}
os.umask(0o077)
env = dict(os.environ, GOMAXPROCS='2', GOMEMLIMIT='1536MiB', FLOW_WORKSPACE_TUTORIAL='off', FLOW_DATABASE_DRIVER=db,
           FLOW_LOADRIG_AGENT_POLLS='1', FLOW_LOADRIG_FIRST_BYTE='on',
           LD_LIBRARY_PATH=str(my/'lib64') if db == 'mysql' else str(pg/'lib') + ':' + str(build/'pg17/usr/lib64'))

def note(*args):
    print('@', time.strftime('%H:%M:%S', time.gmtime()), *args, flush=True)

def safe_lines(name, count=12):
    out = []
    for row in logs[name].read_text(errors='replace').splitlines():
        if re.match(r'^\s*(?:--- FAIL|panic:|\S*loadrig\w*\.go:\d+:)|.*(?:FATAL|ERROR)', row):
            if not any(x in row.lower() for x in ('secret', 'password', 'token', 'key=', '://', 'cookie', 'authorization:')):
                out.append(row[:200])
    return out[:count]

def stop(name):
    p = services[name]
    if p.poll() is None:
        parent = subprocess.check_output(['ps', '-p', str(p.pid), '-o', 'ppid='], text=True).strip()
        assert int(parent) == os.getpid(), name
        # PostgreSQL: SIGINT is the fast shutdown.
        p.send_signal(signal.SIGINT if name == 'postgres' else signal.SIGTERM)
    try:
        rc = p.wait(timeout=120)
    except subprocess.TimeoutExpired:
        p.kill()
        rc = p.wait(timeout=30)
    threads[name].join(10)
    del services[name]
    return rc

def start(name, args, **extra):
    assert name not in services
    path = run_dir/(name+'.log')
    logs[name] = path
    p = subprocess.Popen([str(x) for x in args], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL, env={**env, **extra})
    services[name] = p
    def bounded():
        with path.open('wb') as f:
            remaining = 32 << 20
            for part in iter(lambda: p.stdout.read1(65536), b''):
                if remaining:
                    remaining -= f.write(part[:remaining])
                    f.flush()
    threads[name] = threading.Thread(target=bounded, daemon=True)
    threads[name].start()
    return p

def wait(name, seconds):
    p = services[name]
    rc = p.wait(timeout=seconds)
    threads[name].join(10)
    del services[name]
    if rc:
        for row in safe_lines(name):
            note(row)
        raise RuntimeError(f'{name} exited {rc}')

def test(name, selector, *flags, seconds=600, **extra):
    start(name, [binaries/'loadrig.test', '-test.run', '^TestLoadRig'+selector+'$', '-test.v', '-test.timeout', str(seconds)+'s', *flags], **extra)
    wait(name, seconds+10)
    assert ('--- PASS: TestLoadRig'+selector+' ') in logs[name].read_text(errors='replace'), name

def ready(name, condition, seconds=60):
    for _ in range(seconds*4):
        if services[name].poll() is not None:
            wait(name, 1)
            raise RuntimeError(name+' exited')
        try:
            if condition():
                return
        except OSError:
            pass
        time.sleep(.25)
    raise RuntimeError(name+' startup timeout')

def check_port(port):
    with socket.socket() as probe:
        probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        probe.bind(('127.0.0.1', port))
        probe.listen(1)

def mysql_flags(data):
    return ['--datadir='+str(data/'mysql'), '--mysqlx=OFF', '--bind-address=127.0.0.1', '--port=25834', '--skip-log-bin',
            '--socket='+str(run_dir/'db.sock'), '--pid-file='+str(run_dir/'my.pid'), '--secure-file-priv=NULL', '--max-connections=300',
            '--skip-name-resolve', '--innodb-buffer-pool-size=192M', '--innodb-flush-log-at-trx-commit=2', '--max-allowed-packet=256M',
            *(['--performance-schema=ON', '--performance-schema-digests-size=5000', '--performance-schema-consumer-events-statements-cpu=ON', '--performance-schema-events-statements-history-long-size=500000', '--performance-schema-max-sql-text-length=0'] if diag else ['--performance-schema=OFF']), '--table-open-cache=128', '--innodb-log-buffer-size=16M', '--temptable-max-ram=64M',
            '--innodb-ft-total-cache-size=32M', '--innodb-ft-cache-size=1600000']

def db_args(data, named=False):
    if db == 'mysql' and image:
        mounts = ['-v', f'{run_dir}:{run_dir}', '-v', f'{data}:{data}']
        return ['docker', 'run', '--rm', *(['--name', f'bench-db-{os.getpid()}'] if named else []), '--network', 'host', '--user', f'{os.getuid()}:{os.getgid()}', *mounts, '--entrypoint', 'mysqld', image, *mysql_flags(data)]
    if db == 'mysql':
        return [my/'sbin/mysqld', '--no-defaults', '--basedir='+str(my), '--plugin-dir='+str(my/'lib64/mysql/plugin'),
                '--lc-messages-dir='+str(my/'share/mysql-8.4'), '--character-sets-dir='+str(my/'share/mysql-8.4/charsets'), *mysql_flags(data)]
    args = [pg/'bin/postgres', '-D', data/'pg', '-k', run_dir, '-p', '25835']
    for setting in ('listen_addresses=127.0.0.1', 'max_connections=300', 'shared_buffers=192MB', 'synchronous_commit=off', 'jit=off', 'logging_collector=off'):
        args += ['-c', setting]
    return args

def start_db(data, *extra):
    check_port(dbport)
    start(db, [*db_args(data, bool(diag)), *extra])
    line = 'ready for connections' if db == 'mysql' else 'ready to accept connections'
    ready(db, lambda: line in logs[db].read_text(errors='replace'), 120)

def set_url(pw, key):
    url = f'mysql://flow:{pw}@127.0.0.1:25834/flow_run' if db == 'mysql' else f'postgres://flow:{pw}@127.0.0.1:25835/flow_run?sslmode=disable'
    env.update(FLOW_DATABASE_URL=url, FLOW_CONNECTOR_SECRET_KEY=key)

COUNTS = "SELECT (SELECT COUNT(*) FROM domain_events WHERE event_type='project.updated'),(SELECT COUNT(*) FROM post_commit_jobs)"
REVISION = """SELECT p.phase,(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r
 WHERE r.workspace_key=w.workspace_key AND r.kind='projects_catalog')
 FROM workspace_states w JOIN project_split_state p ON p.workspace_id=w.workspace_id
 JOIN metadata_catalog_collections c ON c.workspace_key=w.workspace_key
 WHERE w.workspace_key='test-workspace' AND p.checkpoint='' AND c.field='projects'
 AND c.phase=2 AND c.omissions=0 AND c.revision<>''"""

def sql(what, marker=None):
    if db == 'mysql':
        args = [binaries/'readiness', what] + ([marker] if marker else [])
        return subprocess.check_output(args, env=env, text=True, timeout=30).strip()
    query = {'counts': COUNTS, 'revision': REVISION, 'prepared': 'DROP TABLE loadrig_project_clone',
             'prepare': f"CREATE TABLE loadrig_project_clone (id INTEGER PRIMARY KEY, marker VARCHAR(32) NOT NULL); INSERT INTO loadrig_project_clone VALUES (1,'{marker}')"}[what]
    pw = env['FLOW_DATABASE_URL'].split('flow:', 1)[1].split('@')[0]
    out = subprocess.check_output([pg/'bin/psql', '-X', '-q', '-At', '-F', ' ', '-v', 'ON_ERROR_STOP=1', '-h', '127.0.0.1', '-p', '25835', '-U', 'flow', '-d', 'flow_run', '-c', query],
                                  env=dict(env, PGPASSWORD=pw), text=True, timeout=30).strip()
    if what == 'revision':
        phase, rev = out.split()
        assert phase == '5', 'catalog not ready'
        return rev
    return out

def check_seed(data):
    seed = json.loads((data/'seed.json').read_text())
    counts = seed['counts']
    assert counts['teams'] == 30 and counts['members'] == 300 and counts['issues'] == 50000 and not seed['problems'], 'unexpected seed'
    assert (data/'fixture.json').stat().st_size > 0

def build_clean():
    global template
    # Both sides start from the database the base seeded, as an upgrade does, so they answer for the same people and issues.
    template = build/'clean-a'
    if template.exists(): return
    assert job.name == 'a', 'the base has to run first'
    data = run_dir/'data'
    data.mkdir(parents=True, mode=0o700)
    pw, key = secrets.token_hex(16), base64.b64encode(secrets.token_bytes(32)).decode()
    (data/'config').write_text(pw+'\n'+key+'\n')
    (data/'mysql').mkdir()
    start('init', [*db_args(data), '--initialize'])
    wait('init', 300)
    (run_dir/'init.sql').write_text(f"CREATE DATABASE flow_run CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;\nCREATE USER 'flow'@'127.0.0.1' IDENTIFIED BY '{pw}';\nGRANT ALL PRIVILEGES ON flow_run.* TO 'flow'@'127.0.0.1';\n")
    start_db(data, '--init-file='+str(run_dir/'init.sql'))
    set_url(pw, key)
    assert db_query('SELECT 1').strip() == '1'  # Before the long seed, not after it.
    began = time.time()
    test('seed', 'Seed', seconds=3600, FLOW_LOADRIG_SEED='1', FLOW_LOADRIG_OUT=str(data), FLOW_LOADRIG_SCALE='1', FLOW_LOADRIG_ISSUES='50000',
         FLOW_LOADRIG_USERS='300', FLOW_LOADRIG_TEAMS='30', GOMEMLIMIT='3GiB', GOMAXPROCS='4')
    check_seed(data)
    # The seed writes accounts and memberships but no directory records, so each member's first project edit would add one and
    # move the policy epoch. Joining writes them in production. Without its mark the servers run their own backfill at the start.
    db_query('DELETE FROM schema_migrations WHERE version=1008')
    counts = sql('counts')
    assert stop(db) == 0
    digest = hashlib.sha256((data/'fixture.json').read_bytes()).hexdigest()
    (data/'ready').write_text('clean '+digest)
    (data/'offline').write_text(json.dumps(dict(counts=counts)))
    data.rename(template)
    note(f'clean database of side {job.name} seeded in {time.time()-began:.0f}s')

def build_template():
    if template.exists():
        note('template already exists')
        return
    assert shutil.disk_usage(job).free > 12 << 30, 'need 12 GiB free'
    data = run_dir/'data'
    data.mkdir(parents=True, mode=0o700)
    pw, key = secrets.token_hex(16), base64.b64encode(secrets.token_bytes(32)).decode()
    (data/'config').write_text(pw+'\n'+key+'\n')
    local = ['-h', str(run_dir), '-p', '25835']
    if db == 'mysql':
        (data/'mysql').mkdir()
        start('init', [*db_args(data), '--initialize'])
        wait('init', 300)
        (run_dir/'init.sql').write_text(f"CREATE DATABASE flow_run CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;\nCREATE USER 'flow'@'127.0.0.1' IDENTIFIED BY '{pw}';\nGRANT ALL PRIVILEGES ON flow_run.* TO 'flow'@'127.0.0.1';\n")
        start_db(data, '--init-file='+str(run_dir/'init.sql'))
    else:
        start('init', [pg/'bin/initdb', '-D', data/'pg', '--encoding=UTF8', '--locale=C', '--auth-local=peer', '--auth-host=scram-sha-256'])
        wait('init', 120)
        start_db(data)
        subprocess.run([pg/'bin/psql', '-X', '-q', '-v', 'ON_ERROR_STOP=1', *local, '-d', 'postgres'],
                       input=f"CREATE ROLE flow LOGIN PASSWORD '{pw}';\nCREATE DATABASE flow_run OWNER flow;\n", text=True, env=env, check=True, timeout=60, stdout=subprocess.DEVNULL)
    set_url(pw, key)
    note('seeding (30 teams, 300 members, 50000 issues)')
    test('seed', 'Seed', seconds=3600, FLOW_LOADRIG_SEED='1', FLOW_LOADRIG_OUT=str(data), FLOW_LOADRIG_SCALE='1', FLOW_LOADRIG_ISSUES='50000',
         FLOW_LOADRIG_USERS='300', FLOW_LOADRIG_TEAMS='30', GOMEMLIMIT='3GiB', GOMAXPROCS='4')
    check_seed(data)
    note('preparing probes and project split')
    fixture = data/'fixture.json'
    test('probes', 'PrepareProbes', '-loadrig.probes', FLOW_LOADRIG_FIXTURE=str(fixture))
    marker = secrets.token_hex(16)
    sql('prepare', marker)
    test('split', 'PrepareProjectSplit', '-loadrig.project-marker='+marker, '-loadrig.project-phase=5', '-loadrig.project-port=25810', seconds=1500, FLOW_LOADRIG_FIXTURE=str(fixture))
    assert 'project split phase=5 catalog=ready' in logs['split'].read_text()
    sql('prepared')
    revision, counts = int(sql('revision')), sql('counts')
    if db == 'postgres':
        subprocess.run([pg/'bin/vacuumdb', *local, '--analyze', 'flow_run'], env=env, check=True, timeout=900, stdout=subprocess.DEVNULL)
    assert stop(db) == 0
    digest = hashlib.sha256(fixture.read_bytes()).hexdigest()
    (data/'ready').write_text(job.name+' '+digest)
    (data/'offline').write_text(json.dumps(dict(tree=job.name, revision=revision, counts=counts, seed=job.name+' '+digest, id=secrets.token_hex(12))))
    assert not template.exists()
    data.rename(template)
    note('template ready', template.name)

DIGESTS = """SELECT COALESCE(DIGEST,''),COUNT_STAR,SUM_TIMER_WAIT/1e12,SUM_LOCK_TIME/1e12,SUM_ROWS_EXAMINED,SUM_ERRORS,SUM_CPU_TIME/1e12,
 REPLACE(REPLACE(LEFT(COALESCE(DIGEST_TEXT,''),900),'\\n',' '),'\\t',' ') FROM performance_schema.events_statements_summary_by_digest"""

def db_query(text, seconds=60):
    pw = env['FLOW_DATABASE_URL'].split('flow:', 1)[1].split('@')[0]
    out = subprocess.run(['docker', 'exec', '-e', 'MYSQL_PWD', f'bench-db-{os.getpid()}', 'mysql', '--protocol=TCP', '-h127.0.0.1', '-P25834', '-uflow', '-N', '-B', '-D', 'flow_run', '-e', text],
                         env=dict(env, MYSQL_PWD=pw), stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=seconds)
    assert out.returncode == 0, 'digest query: '+out.stderr[-200:]
    return out.stdout

def db_status():
    names = "'Innodb_buffer_pool_reads','Innodb_buffer_pool_read_requests','Innodb_data_written','Innodb_row_lock_waits','Innodb_row_lock_time','Created_tmp_tables','Created_tmp_disk_tables'"
    return {k: int(v) for k, v in (row.split('\t') for row in db_query(f"SELECT VARIABLE_NAME,VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME IN ({names})").splitlines())}

def mysqld_threads(_):
    """CPU seconds of mysqld by thread name; ended connection threads are only in the total."""
    out = {}
    for p in Path('/proc').glob('[0-9]*'):
        try:
            if (p/'comm').read_text().strip() != 'mysqld': continue
            def used(path):
                values = path.read_text().rsplit(')', 1)[1].split()
                return (int(values[11])+int(values[12]))/os.sysconf('SC_CLK_TCK')
            out['total'] = out.get('total', 0)+used(p/'stat')
            for t in (p/'task').glob('[0-9]*'):
                name = re.sub('[0-9-]+$', '', (t/'comm').read_text().strip())
                out[name] = out.get(name, 0)+used(t/'stat')
        except (OSError, ValueError, IndexError):
            pass
    return out

def digests():
    found = {}
    for row in db_query(DIGESTS).splitlines():
        parts = row.split('\t')
        if len(parts) == 8:
            found[parts[0]] = [float(x) for x in parts[1:6]]+[parts[7], float(parts[6]), parts[0][:10]]
    return found

SNAPSHOTS = """SELECT (SELECT `COUNT` FROM information_schema.INNODB_METRICS WHERE NAME='trx_rseg_history_len'),t.*,p.* FROM
 (SELECT COUNT(*),COALESCE(SUM(trx_is_read_only),0),COALESCE(MAX(TIMESTAMPDIFF(MICROSECOND,trx_started,NOW(6))),0)/1e6,COALESCE(MAX(IF(trx_is_read_only=1,TIMESTAMPDIFF(MICROSECOND,trx_started,NOW(6)),0)),0)/1e6 FROM information_schema.INNODB_TRX) t,
 (SELECT COUNT(*),COALESCE(SUM(ACCESS_MODE='READ ONLY'),0),COALESCE(MAX(TIMER_WAIT),0)/1e12,COALESCE(MAX(IF(ACCESS_MODE='READ ONLY',TIMER_WAIT,0)),0)/1e12,COALESCE(MAX(IF(ISOLATION_LEVEL='REPEATABLE READ',TIMER_WAIT,0)),0)/1e12
  FROM performance_schema.events_transactions_current WHERE STATE='ACTIVE' AND THREAD_ID<>PS_CURRENT_THREAD_ID()) p"""
SNAPSHOT_NAMES = ['history list length', 'open transactions', 'open read-only', 'oldest open s', 'oldest read-only s', 'P_S active', 'P_S active read-only', 'P_S oldest s', 'P_S oldest read-only s', 'P_S oldest repeatable read s']

class History:
    """MySQL's own list of finished statements, on for one stretch and read after it. Printed: every statement that
    ran while a document save was under way, with connection, start, length, processor time; and the saves themselves."""
    CLOCK = "SELECT UNIX_TIMESTAMP(NOW(6)),TIMER_START DIV 1000 FROM performance_schema.events_statements_current WHERE THREAD_ID=PS_CURRENT_THREAD_ID()"
    def __init__(self):
        self.offsets = []
        self.first = self.clock()
        self.switch('YES')
    def switch(self, on): db_query(f"UPDATE performance_schema.setup_consumers SET ENABLED='{on}' WHERE NAME='events_statements_history_long'")
    def clock(self):
        wall, timer = db_query(self.CLOCK).split()
        self.offsets.append(round(float(wall)*1e9)-int(timer))
        return int(timer)
    def stop(self):
        self.switch('NO'); self.last = self.clock()
        self.saves = [tuple(map(int, m)) for m in re.findall(r'loadrig save start=(\d+) ns=(\d+) code=(\d+) replica=(\d)', logs['drive'].read_text(errors='replace'))]
    def report(self, tag):
        import gzip
        began, offset = time.time(), sorted(self.offsets)[len(self.offsets)//2]
        out = db_query(f"SELECT THREAD_ID,EVENT_ID,COALESCE(NESTING_EVENT_ID,0),TIMER_START DIV 1000,TIMER_WAIT DIV 1000,CPU_TIME DIV 1000,LOCK_TIME DIV 1000,ROWS_EXAMINED,ERRORS,COALESCE(LEFT(DIGEST,10),'-') FROM performance_schema.events_statements_history_long WHERE TIMER_START>={self.first*1000}", 180)
        rows = [r.split('\t') for r in out.splitlines()]
        rows = [[*map(int, r[:9]), r[9]] for r in rows if len(r) == 10]
        note(tag, f'history: {len(rows)} statements in {(self.last-self.first)/1e9:.1f}s, {"LOST the oldest" if len(rows) >= 499000 else "complete"}, clocks differ by up to {(max(self.offsets)-min(self.offsets))/1e6:.2f} ms, {len(self.saves)} saves, read in {time.time()-began:.1f}s')
        note(tag, 'saves [start ms, length ms, code, replica]:', json.dumps([[round((a-offset-self.first)/1e6, 2), round(n/1e6, 2), c, r] for a, n, c, r in self.saves], separators=(',', ':')))
        spans = [(a-offset-20*10**6, a-offset+n+20*10**6) for a, n, _, _ in self.saves]
        near = [r for r in rows if any(r[3] < b and r[3]+r[4] > a for a, b in spans)]
        text, names = {k[:10]: v[5][:240] for k, v in digests().items()}, {}
        lines = [json.dumps([r[0], r[1], r[2], round((r[3]-self.first)/1000), round(r[4]/1000), round(r[5]/1000), round(r[6]/1000), r[7], r[8], names.setdefault(r[9], len(names))], separators=(',', ':')) for r in sorted(near, key=lambda r: r[3])]
        packed = base64.b64encode(gzip.compress(json.dumps({'names': [[k, text.get(k, '')] for k in names], 'rows': 'ROWS'}).replace('"ROWS"', '['+','.join(lines)+']').encode(), 9)).decode()
        parts = [packed[i:i+20000] for i in range(0, len(packed), 20000)]
        note(tag, f'history near saves: {len(near)} statements, {len(packed)>>10} KiB')
        for i, part in enumerate(parts): note(tag, f'history part {i+1}/{len(parts)}', part)

def history_cost(tag):
    """What the list costs: the same 60,000 short statements over one connection, alternately without and with it. Processor time of mysqld."""
    pw = env['FLOW_DATABASE_URL'].split('flow:', 1)[1].split('@')[0]
    query = "SELECT record_key FROM workspace_metadata_records WHERE workspace_key='test-workspace' AND field='projects' ORDER BY record_key LIMIT 1;\n"
    found = {'NO': [], 'YES': []}
    for turn in range(16):
        on = 'YES' if turn % 4 in (1, 2) else 'NO'
        db_query(f"UPDATE performance_schema.setup_consumers SET ENABLED='{on}' WHERE NAME='events_statements_history_long'")
        used, began = mysqld_threads(None)['total'], time.time()
        subprocess.run(['docker', 'exec', '-i', '-e', 'MYSQL_PWD', f'bench-db-{os.getpid()}', 'mysql', '--protocol=TCP', '-h127.0.0.1', '-P25834', '-uflow', '-N', '-B', '-D', 'flow_run'],
                       env=dict(env, MYSQL_PWD=pw), input=query*60000, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True, check=True, timeout=120)
        found[on].append((round(1e6*(mysqld_threads(None)['total']-used)/60000, 2), round(1e6*(time.time()-began)/60000, 2)))
    db_query("UPDATE performance_schema.setup_consumers SET ENABLED='NO' WHERE NAME='events_statements_history_long'")
    middle = {k: [sorted(x[i] for x in v)[len(v)//2] for i in (0, 1)] for k, v in found.items()}
    note(tag, 'history cost, microseconds per statement [mysqld processor, elapsed]: without', json.dumps(found['NO']), 'with', json.dumps(found['YES']), f'medians {middle["NO"]} and {middle["YES"]}')

class Snapshots(threading.Thread):
    """Once per second over one connection: undo history and the age of the oldest transactions. trx_started has whole seconds, P_S has a timer."""
    def __init__(self):
        super().__init__(daemon=True)
        self.done, self.rows, self.error, self.began = threading.Event(), [], '', time.time()
        pw = env['FLOW_DATABASE_URL'].split('flow:', 1)[1].split('@')[0]
        self.client = subprocess.Popen(['docker', 'exec', '-i', '-e', 'MYSQL_PWD', f'bench-db-{os.getpid()}', 'mysql', '--protocol=TCP', '-h127.0.0.1', '-P25834', '-uflow', '-N', '-B', '-n', '-D', 'flow_run'],
                                       env=dict(env, MYSQL_PWD=pw), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, bufsize=1)
    def run(self):
        try:
            while not self.done.is_set():
                began = time.time()
                self.client.stdin.write(SNAPSHOTS.replace('\n', ' ')+';\n'); self.client.stdin.flush()
                line = self.client.stdout.readline()
                if not line:
                    self.error = 'client ended: '+self.client.stderr.read()[-200:]
                    return
                self.rows.append((began-self.began, [float(x) for x in line.split('\t')]))
                self.done.wait(max(0, 1-(time.time()-began)))
        except Exception as error:
            self.error = f'{type(error).__name__} {error}'[:200]
    def report(self, tag):
        self.done.set(); self.join(5); self.client.kill(); self.join(5)
        if self.error: note(tag, 'ERROR snapshots', self.error)
        rows = [r for at, r in self.rows if 5 <= at < 5+WINDOW]
        note(tag, 'snapshots samples', len(rows), 'of', len(self.rows))
        if not rows: return
        for i, name in enumerate(SNAPSHOT_NAMES):
            v = sorted(r[i] for r in rows)
            note(tag, f'snapshots {name}: median={v[len(v)//2]:.3f} p95={v[min(len(v)-1, int(.95*len(v)))]:.3f} max={v[-1]:.3f}')
        for i in (0, 7, 8): note(tag, f'snapshots series {SNAPSHOT_NAMES[i]}:', ' '.join(f'{r[i]:.0f}' if i == 0 else f'{r[i]:.1f}' for r in rows))

class Poll(threading.Thread):
    """Once per second, one replica's own counters during the mix. Second 0 is the start of the driver; the measured window is about 5 to 65."""
    TOTALS = {'pushed': r'pushed\.', 'taken': r'taken\.', 'collapsed': r'collapsed\.', 'queues closed on': r'closedQueue\.',
              'written': r'frame\.(local|remote|ephemeral)\.delivered$', 'copy good enough': r'save\.copy\.installed$', 'copy behind': r'save\.copy\.sql\.'}
    LIMITER = r'(now|save)\.writeSlots?\.'
    def __init__(self, replica, url):
        super().__init__(daemon=True)
        self.replica, self.url, self.done, self.rows, self.failed, self.began = replica, url, threading.Event(), {}, 0, time.time()
        self.stuck, self.stacks = 0, None
    def run(self):
        import urllib.request
        while not self.done.is_set():
            second = int(time.time()-self.began)
            try:
                counts = json.loads(urllib.request.urlopen(self.url+'/stream-counts', timeout=.9).read())
                self.rows[second] = {**{k: sum(v for name, v in counts.items() if re.match(p, name)) for k, p in self.TOTALS.items()},
                                     'now': {k: v for k, v in counts.items() if k == 'now.main.inUse' or k == 'now.copyLag.open' or re.match(self.LIMITER, k) and '~' not in k and '|' not in k}}
            except Exception:
                self.failed += 1
            else:
                self.watch_standstill(second)
            self.done.wait(max(.05, self.began+second+1-time.time()))
    def watch_standstill(self, second):
        """All slots held, somebody waiting and none given back for five polls: keep all goroutine stacks once."""
        import urllib.request
        now, last = self.rows[second]['now'], self.rows.get(second-1, {}).get('now', {})
        released = lambda row: sum(v for k, v in row.items() if k.endswith('.released'))
        full = now.get('now.writeSlots.limit', 0) and now.get('now.writeSlots.held', 0) >= now['now.writeSlots.limit'] and now.get('now.writeSlots.waiting', 0) > 0
        self.stuck = self.stuck+1 if full and last and released(now) == released(last) else 0
        if self.stuck < 5 or self.stacks is not None: return
        try: self.stacks = second, urllib.request.urlopen(self.url+'/debug/pprof/goroutine?debug=2', timeout=10).read()
        except Exception as error: self.stacks = second, f'no stacks: {type(error).__name__}'.encode()
    def report(self, tag):
        self.done.set(); self.join(3)
        tag, seconds = f'{tag} poll replica{self.replica}', sorted(self.rows)
        note(tag, f'samples {len(seconds)} failed {self.failed}')
        if self.stacks:
            import base64, gzip
            note(tag, f'STANDSTILL seen at second {self.stacks[0]}: every slot held, writes waiting, none given back for 5 s')
            packed = base64.b64encode(gzip.compress(self.stacks[1][:8000000], 9)).decode()
            parts = [packed[i:i+20000] for i in range(0, len(packed), 20000)]
            for i, part in enumerate(parts): note(tag, f'stacks {i+1}/{len(parts)}', part)
        if len(seconds) < 2: return
        pairs = list(zip(seconds, seconds[1:]))
        for name in self.TOTALS:
            steps = [(b, self.rows[b][name]-self.rows[a][name]) for a, b in pairs]
            if name in ('collapsed', 'queues closed on'):
                first = next((s for s, n in steps if n > 0), None)
                note(tag, f'first second with {name}:', first)
            note(tag, f'{name} per second:', ' '.join(f'{s}:{n}' for s, n in steps if n))
        # What was pushed and neither taken nor thrown away; it includes what lay there before second 0 as a constant.
        depth = [(s, self.rows[s]['pushed']-self.rows[s]['taken']-self.rows[s]['collapsed']-self.rows[s]['queues closed on']) for s in seconds]
        note(tag, 'queue depth against the first sample:', ' '.join(f'{s}:{n-depth[0][1]}' for s, n in depth))
        for name in sorted({k for s in seconds for k in self.rows[s]['now']}):
            note(tag, name+':', ' '.join(f'{s}:{self.rows[s]["now"].get(name, 0)}' for s in seconds))

def slots_balance(tag, polls):
    """After the mix every slot must be back. Workers still write, so it looks up to ten times, half a second apart."""
    import urllib.request
    for poll in polls:
        for _ in range(10):
            counts = json.loads(urllib.request.urlopen(poll.url+'/stream-counts', timeout=5).read())
            slots = {k: v for k, v in counts.items() if re.match(Poll.LIMITER, k)}
            taken, released = (sum(v for k, v in slots.items() if k.endswith(end)) for end in ('.taken', '.released'))
            held, waiting = slots.get('now.writeSlots.held', 0), slots.get('now.writeSlots.waiting', 0)
            if not slots or taken == released and not held and not waiting: break
            time.sleep(.5)
        busy = sum(1 for row in poll.rows.values() if row['now'].get('now.writeSlots.waiting', 0) > 0)
        note(tag, f'slots replica{poll.replica}:', 'no limiter counters' if not slots else f'taken={taken} released={released} held={held} waiting={waiting} seconds_with_waiting={busy} of {len(poll.rows)}',
             'ok' if not slots or taken == released and not held and not waiting else 'NOT BALANCED')

def write_table(tag, ops):
    """Stored and refused writes per kind; other is every answer that is neither."""
    for name in ('document.update', 'issue.update', 'issue.comment', 'project.update'):
        op = ops.get(name) or {}
        count, ok, refused = op.get('count') or 0, op.get('ok') or 0, (op.get('codes') or {}).get('503', 0)
        note(tag, f'writes {name} requested={count} stored={ok} refused={refused} ({100*refused/max(1, count):.0f}%) other={count-ok-refused} p50={op.get("p50Ms", 0):.0f} p95={op.get("p95Ms", 0):.0f}')

class Sched(threading.Thread):
    """Four times per second, because connections of mysqld live briefly, from /proc/<pid>/task/*/schedstat: time on a processor, and time ready and waiting for one, summed over the threads
    of mysqld and of both servers; and the total of /proc/pressure/cpu. A thread that ends keeps what was last read of it; seen = that share of the process's own total."""
    def __init__(self, pids):
        super().__init__(daemon=True)
        self.procs = {pid: 'replica'+str(i) for i, pid in enumerate(pids)}
        for p in Path('/proc').glob('[0-9]*'):
            try:
                if (p/'comm').read_text().strip() == 'mysqld': self.procs[p.name] = 'mysqld'
            except OSError: pass
        self.done, self.rows, self.error = threading.Event(), [], ''
        self.last, self.sum, self.names, self.took, self.spent = {}, {}, {}, 0, 0
        self.read(True)
        self.began = time.time()
    def read(self, first=False):
        began, ticks = time.time(), {}
        for pid, name in self.procs.items():
            try:
                tasks = os.listdir(f'/proc/{pid}/task')
                f = open(f'/proc/{pid}/stat').read().rsplit(')', 1)[1].split()
                ticks[name] = (int(f[11])+int(f[12]))/os.sysconf('SC_CLK_TCK')  # Threads that ended are in it.
            except OSError: continue
            for t in tasks:
                try:
                    now = [int(v) for v in open(f'/proc/{pid}/task/{t}/schedstat').read().split()]
                    was = self.last.get((pid, t))
                    if was is None or now[0] < was[0]:  # A new thread, or its number was given to a new one.
                        was = now if first else [0, 0, 0]
                        self.names[pid, t] = name+' '+re.sub('[0-9-]+$', '', open(f'/proc/{pid}/task/{t}/comm').read().strip()) if name == 'mysqld' else name
                except (OSError, ValueError) as error:
                    if not isinstance(error, (FileNotFoundError, ProcessLookupError)): self.error = f'{type(error).__name__} {error}'[:160]
                    continue
                for key in {name, self.names.get((pid, t), name)}:
                    total = self.sum.setdefault(key, [0, 0, 0])
                    for i in range(3): total[i] += now[i]-was[i]
                self.last[pid, t] = now
        try: pressure = {row.split()[0]: int(row.rsplit('total=', 1)[1]) for row in open('/proc/pressure/cpu')}
        except (OSError, ValueError, IndexError) as error: pressure, self.error = {}, f'pressure {type(error).__name__}'
        took = time.time()-began
        self.took, self.spent = max(self.took, took), self.spent+took
        return {k: list(v) for k, v in self.sum.items()}, pressure, ticks
    def run(self):
        while not self.done.is_set():
            at = time.time()-self.began
            try: self.rows.append((at, *self.read()))
            except Exception as error: self.error = f'{type(error).__name__} {error}'[:160]
            self.done.wait(max(.1, .25-(time.time()-self.began-at)))
    def report(self, tag):
        self.done.set(); self.join(5)
        note(tag, f'sched samples {len(self.rows)}, longest reading {1000*self.took:.0f} ms, all {self.spent:.2f} s, errors: {self.error or "none"}')
        rows = [r for r in self.rows if 4.5 <= r[0] <= WINDOW+5.5]
        if len(rows) < 2: return
        a, b = rows[0], rows[-1]; span = b[0]-a[0]
        for key in sorted(b[1]):
            run, wait, turns = (b[1][key][i]-a[1].get(key, [0, 0, 0])[i] for i in range(3))
            if run+wait > .02e9*span: note(tag, f'sched {key}: seconds={span:.1f} on_cpu={run/1e9:.2f}s waiting_for_cpu={wait/1e9:.2f}s turns={turns} waiting_share={100*wait/max(run+wait, 1):.1f}%'+(f' seen={100*run/1e9/max(b[3][key]-a[3][key], .01):.0f}%' if key in a[3] and key in b[3] else ''))
        note(tag, 'pressure cpu, share of the window:', json.dumps({k: round((b[2][k]-a[2].get(k, 0))/1e6/span, 3) for k in b[2]}))
        note(tag, 'sched mysqld waiting/on_cpu cores per 2 s:', ' '.join(f'{y[0]:.0f}:{(y[1]["mysqld"][1]-x[1]["mysqld"][1])/1e9/(y[0]-x[0]):.1f}/{(y[1]["mysqld"][0]-x[1]["mysqld"][0])/1e9/(y[0]-x[0]):.1f}' for x, y in zip(self.rows[::8], self.rows[8::8]) if 'mysqld' in x[1]))

class Diagnosis(threading.Thread):
    """CPU seconds per process over the drive, one 45 s CPU profile per replica, and the statements between start and end."""
    def __init__(self, index, metrics, pids):
        super().__init__(daemon=True)
        self.index, self.metrics, self.pids, self.done = index, metrics, pids, threading.Event()
        self.began, self.threads, self.status = time.time(), mysqld_threads(pids), db_status()
        self.before, self.errors, self.rows, self.epochs = digests(), [], [], []
    def cpu(self):
        out = {}
        for p in Path('/proc').glob('[0-9]*'):
            try:
                fields = (p/'stat').read_text().rsplit(')', 1)
                name, values = fields[0].split('(', 1)[1], fields[1].split()
                name = 'replica'+str(self.pids.index(p.name)) if p.name in self.pids else name
                if name == 'loadrig.test' and p.name == str(services['drive'].pid) if 'drive' in services else False:
                    name = 'drive'
                out[name] = out.get(name, 0)+(int(values[11])+int(values[12]))/os.sysconf('SC_CLK_TCK')
            except (OSError, ValueError, IndexError, KeyError):
                pass
        return out
    def run(self):
        def profile(i):
            try:
                import urllib.request
                raw = urllib.request.urlopen(self.metrics[i]+'/debug/pprof/profile?seconds=90', timeout=150).read()
                (run_dir/f'cpu{i}.pb.gz').write_bytes(raw)
            except Exception as error:
                self.errors.append(f'profile {i}: {type(error).__name__} {error}'[:200])
        profiles = [threading.Thread(target=profile, args=(i,)) for i in (0, 1)]
        started = time.time()
        last, at = self.cpu(), started
        while not self.done.wait(10):
            now = self.cpu(); t = time.time()
            try:
                self.epochs.append((round(t-started), db_query('SELECT COALESCE(SUM(epoch),0) FROM workspace_authz_epochs').strip()))
            except Exception as error:
                self.errors.append(f'epoch: {type(error).__name__}')
            self.rows.append((round(at-started), {k: round((v-last.get(k, 0))/(t-at), 2) for k, v in now.items() if v-last.get(k, 0) > .05*(t-at)}))
            last, at = now, t
            if profiles and time.time()-started >= 20:
                for p in profiles: p.start()
                self.profiling, profiles = profiles, []
    def report(self, between):
        """between runs after the closing numbers are taken and before the profiles are read, which costs processor time."""
        self.done.set(); self.join(15)
        for p in getattr(self, 'profiling', []): p.join(120)
        tag = f'run {self.index}: diag'
        note(tag, 'cores', os.cpu_count())
        try:
            info = dict(line.split(':', 1) for line in open('/proc/cpuinfo') if ':' in line)
            info = {k.strip(): v.strip() for k, v in info.items()}
            note(tag, 'cpu model', info.get('model name'), 'MHz', info.get('cpu MHz'), 'cache', info.get('cache size'))
        except (OSError, ValueError) as error:
            note(tag, 'cpu model unknown', type(error).__name__)
        note(tag, 'policy epoch (all workspaces) by second', ' '.join(f'{at}s:{value}' for at, value in self.epochs))
        for at, row in self.rows:
            note(tag, f'cpu cores used from {at}s', json.dumps(dict(sorted(row.items(), key=lambda x: -x[1])[:7])))
        try:
            after = digests()
            rows = []
            for key, v in after.items():
                b = self.before.get(key, [0]*8)
                if v[0] > b[0]: rows.append([v[i]-b[i] for i in range(5)]+[v[5], v[6]-b[6], v[7]])
            threads = mysqld_threads(self.pids)
            spent = {k: round(v-self.threads.get(k, 0), 1) for k, v in threads.items() if v-self.threads.get(k, 0) > .05}
            window, total = time.time()-self.began, sum(r[6] for r in rows)
            note(tag, 'mysqld', json.dumps(dict(seconds=round(window, 1), statementCPU=round(total, 1), threads=spent, status={k: v-self.status.get(k, 0) for k, v in db_status().items()})))
            covered = 0
            for i, r in enumerate(sorted(rows, key=lambda r: -r[6])):
                if i >= 60 and covered > .97*total: break
                covered += r[6]
                note(tag, f'stmt {r[7]} cpu={r[6]:.3f}s elapsed={r[1]:.1f}s calls={r[0]:.0f} rows={r[3]:.0f} covered={100*covered/max(total, .001):.1f}% | {r[5][:700]}')
            note(tag, f'statements: {sum(r[0] for r in rows):.0f} calls, {sum(r[1] for r in rows):.1f}s total, {sum(r[2] for r in rows):.1f}s lock')
            for r in sorted(rows, key=lambda r: -r[1])[:35]:
                note(tag, f'sql {r[1]:.1f}s calls={r[0]:.0f} avg={1000*r[1]/r[0]:.1f}ms lock={r[2]:.1f}s rows={r[3]:.0f} err={r[4]:.0f} | {r[5][:420]}')
        except Exception as error:
            self.errors.append(f'digests: {type(error).__name__} {error}'[:300])
        between()
        for i in (0, 1):
            path = run_dir/f'cpu{i}.pb.gz'
            if not path.is_file(): continue
            for flags, limit in ((['-top', '-nodecount=22'], 28), (['-top', '-cum', '-nodecount=130'], 136), (['-tagfocus=step=install', '-top', '-cum', '-nodecount=90'], 96)):
                out = subprocess.run(['go', 'tool', 'pprof', *flags, str(binaries/'flow-server'), str(path)], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, timeout=120)
                for line in out.stdout.splitlines()[:limit]: note(tag, f'pprof{i}', line[:200])
            path.unlink()
        for error in self.errors: note(tag, 'ERROR', error)

def owner_grants(tag):
    """Documents whose stored row does not name its creator's grant. A first save on main stores it."""
    try:
        policy = "JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.permissions')"
        creator = "JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.creator.id'))"
        note(tag, 'documents, without a stored owner grant:', db_query(f"SELECT COUNT(*),SUM(COALESCE(JSON_CONTAINS({policy},JSON_OBJECT('subjectType','user','subjectId',{creator})),0)=0) FROM workspace_metadata_records WHERE workspace_key='test-workspace' AND field='documents' AND JSON_VALID(CONVERT(data USING utf8mb4))").strip())
    except Exception as error:
        note(tag, 'ERROR owner grants', f'{type(error).__name__} {error}'[:200])

stage_marks, answers_500 = [], []

def stage_mark(name): stage_marks.append((time.time(), name))

def drive_500s():
    """The rig's own line for every answer 500 (operation, replica, request id); each start of the drive overwrites its log."""
    if 'drive' in logs:
        answers_500.extend((stage_marks[-1][1] if stage_marks else '?', row.strip()[:300]) for row in logs['drive'].read_text(errors='replace').splitlines() if 'loadrig HTTP 500' in row)

def server_errors(index):
    """Rows of level ERROR, and refused requests with their cause: at most 200 of each per replica, request ids kept."""
    import datetime
    private = ('secret', 'password', 'token', 'key=', '://', 'cookie', 'authorization:')
    def shown(row, width):
        found, at = re.match(r'time=(\S+)', row), '?'
        try:
            moment = datetime.datetime.fromisoformat(found[1]).timestamp()
            at = ([name for began, name in stage_marks if began <= moment] or ['before the solo part'])[-1]
        except Exception: pass
        if any(x in row.lower() for x in private):  # Never print it, but say that it was there and which request it was.
            row = ' '.join(re.findall(r'(?:time|level|request_id|method|path|cause)=[^\s"]+', row))+' (rest withheld)'
        return f'[{at}] '+row[:width]
    rows = {}
    for name in ('replica0', 'replica1'):
        rows[name] = logs[name].read_text(errors='replace').splitlines()
        bad = [row for row in rows[name] if re.search(r'level=ERROR|^panic:|fatal error:|(?i:deadlock)', row)]
        refused = [row for row in rows[name] if re.search(r'retry_after=|msg="(?:write|read) refused', row) and row not in bad]
        note(f'run {index}: diag error rows {name}: {len(bad)}, refused {len(refused)}, log bytes {logs[name].stat().st_size}')
        for row in bad[:200]: note(f'run {index}: diag error {name}', shown(row, 900))
        for row in refused[:200]: note(f'run {index}: diag refused {name}', shown(row, 330))
    note(f'run {index}: diag answers 500: {len(answers_500)}')
    for at, line in answers_500[:64]:
        note(f'run {index}: diag answer 500 [{at}]', line)
        name, found = re.search(r'replica=(\d)', line), re.search(r'request_id=([0-9a-f]{32})', line)
        for row in [r for r in rows.get('replica'+name[1], []) if found[1] in r][:10] if name and found else (): note(f'run {index}: diag answer 500 row', shown(row, 900))

reasons = []

def note_stretches(where, replica, codes):
    """Stretches of one revision, so without a write, in which a replica's copy was seen behind for over a second."""
    n = sum(v for k, v in codes.items() if re.match(r'save\.copyLag\.\w+\.over1s$', k))
    open_ms = codes.get('now.copyLag.longest.end', 0)//10**6
    if n or open_ms > 1000: reasons.append((replica, f'{where}: {n} ended stretches over 1 s, open at the end {open_ms} ms'))

def keep_logs(index):
    """The whole server log of both replicas if a stretch over 1 s or an answer 500 was seen; rows with private words only as time and id."""
    import base64, gzip
    for at, line in answers_500: reasons.append(('answer 500', f'{at}: {line[:200]}'))
    for replica, why in reasons[:40]: note(f'run {index}: diag keep log because {replica}', why)
    if not reasons: return note(f'run {index}: diag keep log: no reason')
    private = ('secret', 'password', 'token', 'key=', '://', 'cookie', 'authorization:')
    for name in ('replica0', 'replica1'):
        rows = [row[:2000] if not any(x in row.lower() for x in private) else ' '.join(re.findall(r'(?:time|level|request_id)=[^\s"]+', row))+' (rest withheld)'
                for row in logs[name].read_text(errors='replace').splitlines()]
        packed = base64.b64encode(gzip.compress('\n'.join(rows)[-3000000:].encode(), 9)).decode()
        parts = [packed[i:i+20000] for i in range(0, len(packed), 20000)]
        for i, part in enumerate(parts): note(f'run {index}: diag kept log {name} {i+1}/{len(parts)}', part)

def solo_drive(index, pids, drive_env):
    """The report of the last operation stays as the run's report; its numbers mean nothing."""
    tag, probe = f'run {index}: diag solo', Diagnosis(index, [], pids)
    mix = 'issue.update=25,issue.comment=15,document.update=10,project.update=8,sync.changes=8,notifications=8,issue.detail=6'
    names = [part.split('=')[0] for part in mix.split(',')]
    for turn, name in enumerate(['warm-up', 'idle', *names, *names]):
        stage_mark(f'solo {name} round {1+(turn-2)//len(names) if turn > 1 else 0}')
        before, cpu, began = digests(), probe.cpu(), time.time()
        op = {}
        if name == 'idle':
            time.sleep(8)
        else:
            history = History() if name == 'document.update' else None
            start('drive', [binaries/'loadrig.test', '-test.run', '^TestLoadRigDrive$', '-test.v', '-test.timeout', '120s'],
                  **{**drive_env, 'FLOW_LOADRIG_VUS': '1', 'FLOW_LOADRIG_DURATION': '8s', 'FLOW_LOADRIG_WARMUP': '0s', 'FLOW_LOADRIG_THINK': '100ms',
                     'FLOW_LOADRIG_STREAMS': '0', 'FLOW_LOADRIG_MIX': mix if name == 'warm-up' else name+'=1'})
            wait('drive', 130)
            if history: history.stop()
            drive_500s()
            ops = json.loads((run_dir/'reports'/(label+'.json')).read_text())['ops']
            op = ops.get(name) or {}
            for replica in ('stream.replica0', 'stream.replica1'):  # The installed copies in this round, warm-up included.
                codes = (ops.get(replica) or {}).get('codes') or {}
                note_stretches(name, replica, codes)
                note(tag, name, 'copies', replica, json.dumps({k: v for k, v in sorted(codes.items()) if re.match(r'save\.(copy|copyLag|refresh|catchUp)\.|now\.copyLag|snapshot\..*(installedPolicy|sqlPolicy)$', k) and '.sql|' not in k}, separators=(',', ':')))
            time.sleep(2)  # The replicas follow the writes.
        seconds, after, spent = time.time()-began, digests(), probe.cpu()
        if name == 'warm-up': continue
        if name == 'document.update': history.report(f'{tag} alone')
        rows = []
        for key, v in after.items():
            b = before.get(key, [0]*8)
            if v[0] > b[0] and 'performance_schema' not in v[5]: rows.append([v[i]-b[i] for i in range(5)]+[v[5], v[6]-b[6], v[7]])
        n = op.get('count') or 1
        used = {k: round(1000*(spent.get(k, 0)-cpu.get(k, 0))/n, 1) for k in ('mysqld', 'replica0', 'replica1')}
        note(tag, name, f'requests={n} ok={op.get("ok")} codes={json.dumps(op.get("codes"))} p50={op.get("p50Ms")} seconds={seconds:.1f} cpu_ms_per_request={json.dumps(used)}'
             f' statements={sum(r[0] for r in rows)/n:.1f} sql_ms={1000*sum(r[1] for r in rows)/n:.1f} lock_ms={1000*sum(r[2] for r in rows)/n:.1f} rows={sum(r[3] for r in rows)/n:.0f}')
        note(tag, name, 'digests', f'n={n} cpu={sum(r[6] for r in rows):.3f}s', json.dumps({r[7]: [round(r[0]), round(1000*r[6], 2)] for r in sorted(rows, key=lambda r: -r[6])}, separators=(',', ':')))
        for r in sorted(rows, key=lambda r: -r[1])[:22]:
            note(tag, name, f'sql ms={1000*r[1]/n:.2f} calls={r[0]/n:.2f} rows={r[3]/n:.0f} lock={1000*r[2]/n:.2f} | {r[5][:300]}')

def busy_percent():
    def read():
        v = [int(x) for x in open('/proc/stat').readline().split()[1:9]]
        return sum(v), v[3]+v[4]
    total, idle = read()
    time.sleep(2)
    total2, idle2 = read()
    return round(100*(1-(idle2-idle)/max(total2-total, 1)), 1)

def lock_measurement():
    """Exclusive over test jobs on the shared builder: bench.lock and runner.lock."""
    files = [open(lr/'bench.lock', 'a'), open(build/'runner.lock', 'a')]
    began = time.time()
    note('waiting for the measurement lock')
    for f in files:
        fcntl.flock(f, fcntl.LOCK_EX)
    note(f'locked after {time.time()-began:.0f}s')
    return files, round(time.time()-began)

def listening(port, redis=False):
    with socket.create_connection(('127.0.0.1', port), timeout=1) as conn:
        if redis:
            conn.sendall(b'*1\r\n$4\r\nPING\r\n')
            return conn.recv(32).strip() == b'+PONG'
        return True

def healthy(port):
    c = http.client.HTTPConnection('127.0.0.1', port, timeout=2)
    try:
        c.request('GET', '/api/health')
        return c.getresponse().status == 200
    finally:
        c.close()

def clear_run():
    assert run_dir.parent == job and run_dir.name == 'run'
    if run_dir.exists():
        shutil.rmtree(run_dir)

WINDOW, TRIAL = 120, False
RATES = (28,)  # requests per second; above 40 only while this side held at the step before
BASE = dict(part.split('=') for part in 'issue.detail=965,sync.changes=192,issue.update=182,notifications=175,issue.comment=114,document.update=41,project.update=15'.split(','))

def planned_mix(rate):
    """Requests per minute of each operation. 28 is the plan of N1 to the request, the others keep its shares."""
    base = {k: int(v) for k, v in BASE.items()}
    if rate == 28: return ','.join(f'{k}={v}' for k, v in base.items())
    exact = {k: v*rate*60/sum(base.values()) for k, v in base.items()}
    counts = {k: int(v) for k, v in exact.items()}
    for k in sorted(exact, key=lambda k: counts[k]-exact[k])[:rate*60-sum(counts.values())]: counts[k] += 1
    return ','.join(f'{k}={v}' for k, v in counts.items())

def mysqld_seconds(): return mysqld_threads(None).get('total', 0)

def queues():
    names = ('events without a number', 'jobs after a commit', 'webhook deliveries open')
    return dict(zip(names, map(int, db_query("SELECT (SELECT COUNT(*) FROM domain_event_sequencing),(SELECT COUNT(*) FROM post_commit_jobs),(SELECT COUNT(*) FROM webhook_deliveries WHERE status IN ('pending','retrying','delivering'))").split())))

def open_repairs():
    """What makes a server read the journal as incomplete: a scheduled resync, rows of an unfinished write, a journal that is off; and collections of the catalog not yet built."""
    names = ('resync open', 'dirty rows', 'collections open', 'journal mode')
    return dict(zip(names, db_query("SELECT (SELECT COUNT(*) FROM record_journal_coverage),(SELECT COUNT(*) FROM record_journal_dirty),(SELECT COUNT(*) FROM metadata_catalog_collections WHERE phase<>2),(SELECT CONCAT(enabled,'/',capturing) FROM record_journal_mode WHERE id=1)").split()))

def capture():
    try: return db_query("SELECT CONCAT(mode,'/',triggers) FROM record_journal_capture WHERE id=1").strip()
    except Exception: return 'not stored'  # Only for the log.

def repaired(found): return all(found.get(k) == '0' for k in ('resync open', 'dirty rows', 'collections open')) and found.get('journal mode') == '1/1'

def drain(tag, idle):
    """Until no event waits for its number, no more jobs than before the first rate wait, and mysqld is as idle as then for 6 s. At most 120 s."""
    began, spent, quiet, first = time.time(), mysqld_seconds(), 0, None
    while True:
        at, used = time.time(), mysqld_seconds()
        time.sleep(3)
        cores, left = (mysqld_seconds()-used)/(time.time()-at), queues()
        first = first or left
        calm = cores <= idle['cores']+.1 and not left['events without a number'] and left['jobs after a commit'] <= idle['jobs after a commit']+5
        quiet = quiet+1 if calm else 0
        took = time.time()-began
        if quiet == 2 or took > 120: break
    note(tag, f'drain {"done" if quiet == 2 else "NOT DONE"} after {took-6*(quiet == 2):.0f}s, mysqld {mysqld_seconds()-spent:.1f}s in {took:.0f}s, last {cores:.2f} cores, at the start {json.dumps(first)}, at the end {json.dumps(left)}')
    return quiet == 2

def own_limits(tag, doc, drained):
    """The first rate at which one of these is broken is the rate at which the side turns."""
    codes, broken = (doc['ops'].get('planned') or {}).get('codes') or {}, []
    planned, unsent = (sum(v for k, v in codes.items() if k.startswith(what)) for what in ('planned.', 'unsent.'))
    refused = sum(((doc['ops'].get(k) or {}).get('codes') or {}).get('503', 0) for k in BASE)
    if unsent+refused > .01*planned: broken.append(f'unsent {unsent} + refused {refused} of {planned}')
    if not drained: broken.append('queues did not drain')
    slow = {k: round((doc['ops'].get(k) or {}).get('p95Ms') or 0) for k in BASE}
    broken += [f'{k} p95 {v} ms' for k, v in slow.items() if v > 2000]
    note(tag, 'OWN LIMITS', 'broken: '+'; '.join(broken) if broken else 'kept', f'(planned {planned}, unsent {unsent}, refused {refused})')
    return broken

stopped = lr/'first-side-invalid'

def plan_problems(index, doc, mix):
    """What makes a side useless for the comparison. A request that never started because its user still waited
    for an answer is in the report as unsent: that is a result, as long as others of its kind started late or were refused."""
    codes, problems = (doc['ops'].get('planned') or {}).get('codes') or {}, []
    seconds = doc.get('measuredSeconds') or 0
    note(f'run {index}: diag planned window {seconds:.1f}s, requests started late by ms', json.dumps({k: codes.get('lateMs.'+k) for k in ('p50', 'p95', 'max')}))
    if seconds < .9*WINDOW: problems.append(f'the mix lasted {seconds:.1f}s')
    for part in mix.split(','):
        name, rate = part.split('='); rate = int(rate)*WINDOW/60
        planned, unsent, late = (codes.get(k+'.'+name, 0) for k in ('planned', 'unsent', 'late'))
        op = doc['ops'].get(name) or {}
        refused = (op.get('codes') or {}).get('503', 0)
        note(f'run {index}: diag planned {name} planned={planned} sent={planned-unsent} unsent_overdue={unsent} late={late} answered={op.get("count", 0)} ok={op.get("ok", 0)} refused={refused}')
        # The window starts inside a minute of the plan, so one request more or less is normal.
        if planned < 0.9*rate-(1 if WINDOW == 60 else 3): problems.append(f'{name}: {planned} requests in the report, the rate is {rate}')
        elif planned-unsent < 0.9*planned and not late+refused: problems.append(f'{name}: {planned-unsent} of {planned} sent, not explained')
        elif planned-unsent > 0 and not op.get('count'): problems.append(f'{name}: {planned-unsent} sent, none in the results')
    return problems

class SetupFailed(Exception):
    pass

def run_rate(index, rate, metrics, pids, drive_env, idle):
    tag = f'run {index}: diag'
    note(f'{tag} rate {rate} begins:', planned_mix(rate))
    report = run_dir/'reports'/(label+'.json')
    report.unlink(missing_ok=True)  # An older report must not pass for this one.
    history = History()  # Before the driver starts, so that nothing of it runs in the window.
    start('drive', [binaries/'loadrig.test', '-test.run', '^TestLoadRigDrive$', '-test.v', '-test.timeout', '420s', '-loadrig.planned='+planned_mix(rate)], **drive_env)
    stage_mark(f'rate {rate}')
    watchers = {}
    for name, make in (('diagnosis', lambda: Diagnosis(index, metrics, pids)), ('snapshots', Snapshots), ('sched', lambda: Sched(pids)), ('poll0', lambda: Poll(0, metrics[0])), ('poll1', lambda: Poll(1, metrics[1]))):
        try:
            watchers[name] = make(); watchers[name].start()
        except Exception as error:
            watchers.pop(name, None)
            note(f'{tag} ERROR {name} {type(error).__name__} {error}'[:300])
    failure = None
    try: wait('drive', 430)
    except RuntimeError as error: failure = str(error)
    stage_mark(f'after rate {rate}')
    history.stop()
    drive_500s()
    drained = []
    def between():
        drained.append(drain(f'{tag} rate {rate}', idle))
        try: slots_balance(tag, [w for n, w in watchers.items() if n.startswith('poll')])
        except Exception as error: note(f'{tag} ERROR slots {type(error).__name__} {error}'[:300])
    for name in ('sched', 'poll0', 'poll1', 'snapshots'):  # Stop them first: they read during the drain otherwise.
        if name in watchers: watchers[name].done.set()
    if 'diagnosis' in watchers: watchers['diagnosis'].report(between)
    if not drained: between()
    for name in ('sched', 'poll0', 'poll1', 'snapshots'):
        try:
            if name in watchers: watchers[name].report(tag)
        except Exception as error: note(f'{tag} ERROR {name} {type(error).__name__} {error}'[:300])
    history.report(f'{tag} mix')
    if not report.is_file():
        for name in ('drive', 'replica0', 'replica1'):
            for row in safe_lines(name): note(name, row)
        raise RuntimeError(f'the drive wrote no report at rate {rate}: {failure}')
    if failure: note(f'{tag} ERROR drive {failure}'[:300])
    doc = json.loads(report.read_text())
    doc.pop('samples', None)
    for name, op in sorted(doc['ops'].items()):
        note(f'run {index}: diag mix {name} requests={op.get("count")} ok={op.get("ok")} codes={json.dumps(op.get("codes"))} p50={op.get("p50Ms")} p95={op.get("p95Ms")}')
    write_table(tag, doc['ops'])
    for replica in ('stream.replica0', 'stream.replica1'): note_stretches(f'rate {rate}', replica, (doc['ops'].get(replica) or {}).get('codes') or {})
    epochs = doc.get('policyEpochs') or {}
    moves = {}
    for move in epochs.get('moves') or []:
        kind = ('window ' if 0 <= move['atMs'] < 1000*WINDOW else 'outside ')+', '.join(sorted(move['records']))
        moves[kind] = moves.get(kind, 0)+move['steps']
    note(f'run {index}: diag policy epoch moves', json.dumps({k: epochs.get(k) for k in ('capture', 'triggers', 'beforeTraffic', 'start', 'end', 'afterDrain', 'unattributed', 'failures')}), json.dumps(moves))
    rt = dict(doc.get('realtime') or {})
    rt.pop('projectUpdate', None)
    note(f'run {index}: stream totals {json.dumps(rt)[:1500]}')
    return doc, drained[0]

def measure(index, retries=0):
    clear_run()
    run_dir.mkdir(mode=0o700)
    if solo: build_clean()
    data = run_dir/'copy'
    assert template.is_dir() and not template.is_symlink() and (template/'ready').is_file(), f'missing template {template.name}'
    assert not any(p.is_symlink() for p in template.rglob('*'))
    size = sum(p.stat().st_size for p in template.rglob('*') if p.is_file())
    assert shutil.disk_usage(job).free > size*2 + (5 << 30), 'not enough free disk for a template copy'
    note(f'run {index}: copying the template ({size >> 20} MiB)')
    shutil.copytree(template, data)
    (run_dir/'uploads').mkdir()
    (run_dir/'reports').mkdir()
    pw, key = (data/'config').read_text().splitlines()
    check_seed(data)
    fixture = data/'fixture.json'
    assert (data/'ready').read_text().split()[1] == hashlib.sha256(fixture.read_bytes()).hexdigest()
    os.sync()
    locks, waited = ([], 0) if ci else lock_measurement()
    try:
        deadline = time.time()+90
        busy = busy_percent()
        while busy > 15 and time.time() < deadline:
            busy = busy_percent()
        note(f'run {index}: machine busy {busy}% before start')
        for port in (25810, 25811, 25820, 25821, 25891, 25892):
            check_port(port)
        if diag:
            (run_dir/'diag.sql').write_text("GRANT SELECT ON performance_schema.* TO 'flow'@'127.0.0.1';\nGRANT PROCESS ON *.* TO 'flow'@'127.0.0.1';\nGRANT UPDATE ON performance_schema.setup_consumers TO 'flow'@'127.0.0.1';\n")
        start_db(data, *(['--init-file='+str(run_dir/'diag.sql')] if diag else []))
        set_url(pw, key)
        snapshot = json.loads((data/'offline').read_text())
        assert (solo or snapshot['revision'] == int(sql('revision'))) and snapshot['counts'] == sql('counts'), 'copy differs from the offline snapshot'
        start('redis', [binaries/'loadrig.test', '-test.run', '^TestLoadRigRedis$', '-test.timeout', '60m'], FLOW_LOADRIG_REDIS_ADDR='127.0.0.1:25892')
        ready('redis', lambda: listening(25892, True))
        start('model', [binaries/'loadrig.test', '-test.run', '^TestLoadRigFakeModel$', '-test.timeout', '60m'], FLOW_LOADRIG_FAKE_MODEL_ADDR='127.0.0.1:25891')
        ready('model', lambda: listening(25891))
        bases, metrics, pids = [], [], []
        for i in (0, 1):
            port, name = 25810+i, 'replica'+str(i)
            bases.append('http://127.0.0.1:'+str(port))
            metrics.append('http://127.0.0.1:'+str(port+10))
            proc = start(name, [binaries/'flow-server'], FLOW_REDIS_MODE='standalone', FLOW_REDIS_ADDRS='127.0.0.1:25892', FLOW_REDIS_PREFIX='loadrig',
                         FLOW_AGENT_ENABLED='true', FLOW_AGENT_PROTOCOL='openai-chat-completions', FLOW_AGENT_BASE_URL='http://127.0.0.1:25891/v1',
                         FLOW_AGENT_API_KEY='loadrig-fake', FLOW_AGENT_MODEL='loadrig-fake', FLOW_HTTP_ADDR=bases[-1][7:], FLOW_APP_URL=bases[-1],
                         FLOW_STORAGE_LOCAL_PATH=str(run_dir/'uploads'), FLOW_LOADRIG_METRICS_ADDR=metrics[-1][7:], FLOW_LOG_LEVEL='warn',
                         FLOW_DATABASE_MAX_OPEN_CONNS=os.environ.get('BENCH_POOL', '2'), FLOW_LOADRIG_DIAGNOSE_REALTIME='1')
            ready(name, lambda: healthy(port), 900 if solo else 200)
            pids.append(str(proc.pid))
        counts_before = sql('counts')
        mix = 'issue.update=25,issue.comment=15,document.update=10,project.update=8,sync.changes=8,notifications=8,issue.detail=6'
        note(f'run {index}: driving 50 users, 5s warm-up, {WINDOW}s measured, rates {RATES}'+(', TRIAL: no number counts' if TRIAL else ''))
        note(f'run {index}: diag consumers', db_query("SELECT GROUP_CONCAT(CONCAT(NAME,'=',ENABLED) ORDER BY NAME),VERSION() FROM performance_schema.setup_consumers WHERE NAME LIKE '%statements%'").strip()) if diag else None
        drive_env = dict(
              FLOW_LOADRIG_DRIVE='1', FLOW_LOADRIG_DIAGNOSE_500='1', FLOW_LOADRIG_OUT=str(run_dir/'reports'), FLOW_LOADRIG_LABEL=label, FLOW_LOADRIG_FIXTURE=str(fixture),
              FLOW_LOADRIG_BASES=','.join(bases), FLOW_LOADRIG_METRICS=','.join(metrics), FLOW_LOADRIG_PIDS=','.join(pids),
              FLOW_LOADRIG_TOPOLOGY={'mysql': 'mysql2', 'postgres': 'pg2'}[db], FLOW_LOADRIG_VUS='50', FLOW_LOADRIG_DURATION=f'{WINDOW}s',
              FLOW_LOADRIG_WARMUP='5s', FLOW_LOADRIG_THINK='300ms', FLOW_LOADRIG_STREAMS='25', FLOW_LOADRIG_MIX=mix,
              FLOW_LOADRIG_MODEL='fake', FLOW_LOADRIG_AGENT_EVERY='0s', FLOW_LOADRIG_AGENT_MAX='0')
        if solo:
            began = time.time()
            while True:  # Migrations and the journal and catalog of a fresh database are finished in the background.
                state = db_query("SELECT (SELECT COUNT(*) FROM record_journal_coverage),(SELECT CONCAT(enabled,'/',capturing) FROM record_journal_mode WHERE id=1),(SELECT COUNT(*) FROM metadata_catalog_collections WHERE phase<>2)").split()
                if state[:2] == ['0', '1/1'] and state[2] == '0' or time.time()-began > 240: break
                time.sleep(3)
            directory = "SELECT COUNT(*) FROM workspace_memberships m WHERE m.status='active' AND m.role<>'app' AND NOT EXISTS (SELECT 1 FROM workspace_metadata_records r WHERE r.field='users' AND r.record_key=m.user_id)"
            while (missing := db_query(directory).strip()) != '0' and time.time()-began < 240: time.sleep(3)
            note(f'run {index}: diag solo members without a directory record: {missing}')
            assert missing == '0', 'the member directory was not filled'
            note(f'run {index}: diag solo journal gaps, mode, open catalog collections: {state} after {time.time()-began:.0f}s')
            owner_grants(f'run {index}: diag before all')
            if TRIAL and job.name == 'a': history_cost(f'run {index}: diag')
            solo_drive(index, pids, drive_env)
            owner_grants(f'run {index}: diag before the mix')
            (run_dir/'reports'/(label+'.json')).unlink(missing_ok=True)  # The last solo round's report must not pass for the mix.
        assert solo, 'the rates run after the one-user part only'
        time.sleep(5)
        used = mysqld_seconds(); time.sleep(10)
        idle = dict(queues(), cores=(mysqld_seconds()-used)/10)
        note(f'run {index}: diag idle before the first rate', json.dumps(idle))
        began = time.time()
        while not repaired(found := open_repairs()) and time.time()-began < 120: time.sleep(3)
        note(f'run {index}: diag REPAIR before the load:', 'none open' if repaired(found) else 'OPEN', json.dumps(found), 'capture', capture(), f'after {time.time()-began:.0f}s')
        if not repaired(found): raise RuntimeError('a repair is still open before the load, nothing was measured')
        docs, broken, problems = {}, {}, []
        for rate in RATES:
            if rate > 40 and (broken.get(rate-6) or TRIAL and rate > 34):
                note(f'run {index}: diag rate {rate} not run: '+('trial' if TRIAL else f'this side did not hold at {rate-6}'))
                break
            docs[rate], drained = run_rate(index, rate, metrics, pids, drive_env, idle)
            broken[rate] = own_limits(f'run {index}: diag rate {rate}', docs[rate], drained)
            problems += [f'rate {rate}: {p}' for p in plan_problems(index, docs[rate], planned_mix(rate))]
            found = open_repairs()
            note(f'run {index}: diag REPAIR after the load:', 'none open' if repaired(found) else 'OPEN', json.dumps(found))
            note(f'run {index}: diag rate {rate} ends')
            if not drained and not TRIAL: break
        note(f'run {index}: diag TURNS at', next((r for r in RATES if broken.get(r)), f'none of {list(docs)}'), json.dumps(broken))
        owner_grants(f'run {index}: diag after all rates')
        driver = 'passed'
        exited = [n for n in ('replica0', 'replica1', 'redis', 'model') if services[n].poll() is not None]
        for name in ('replica1', 'replica0', 'redis', 'model'):
            stop(name)
        counts_after = sql('counts')
        stop(db)
    finally:
        for name in list(services):
            stop(name)
        for f in locks:
            f.close()
    doc = docs[28]  # Everything else is in the log.
    resyncs = {}
    for name in ('replica0', 'replica1'):
        for reason in re.findall(r'loadrig realtime resync" reason=([a-z-]+)', logs[name].read_text(errors='replace')):
            resyncs[name+' '+reason] = resyncs.get(name+' '+reason, 0)+1
    note(f'run {index}: resync reasons {json.dumps(resyncs)}')
    panics = sum(len(re.findall(r'(?m)^panic:|fatal error:', logs[n].read_text(errors='replace'))) for n in ('replica0', 'replica1'))
    doc['bench'] = dict(db=db, run=index, driver=driver, exitedEarly=exited, panics=panics, lockWaitSeconds=waited, busyBeforePercent=busy, setupRetries=retries,
                        projectEvents=int(counts_after.split()[0])-int(counts_before.split()[0]), template=template.name)
    (results/f'{index}.json').write_text(json.dumps(doc, separators=(',', ':')))
    try:
        server_errors(index)
        keep_logs(index)
    except Exception as error:
        note(f'run {index}: diag ERROR error rows {type(error).__name__} {error}'[:300])
    # Why requests failed: the replicas' own error lines, with ids and numbers removed, most frequent first.
    causes = {}
    for name in ('replica0', 'replica1'):
        for row in logs[name].read_text(errors='replace').splitlines():
            if re.search(r'(?i)error|failed|deadlock|refused|stale|busy|journal repair', row) and not any(x in row.lower() for x in ('secret', 'password', 'token', 'key=', '://', 'cookie', 'authorization:')):
                row = re.sub(r'[0-9a-zA-Z_-]*[0-9][0-9a-zA-Z_.:-]*', '#', row)[:260]
                causes[row] = causes.get(row, 0)+1
    for row, n in sorted(causes.items(), key=lambda x: -x[1])[:15]:
        note(f'run {index}: log {n}x {row}')
    if problems: raise RuntimeError('this side is not valid: '+'; '.join(problems))
    note(f'run {index}: done, 503 total {sum((o.get("codes") or {}).get("503", 0) for o in doc["ops"].values())}')
    clear_run()

def interrupted(*unused):
    raise InterruptedError()

for sig in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
    signal.signal(sig, interrupted)
results.mkdir(exist_ok=True)
if stopped.exists(): raise SystemExit('not run: the first side was not valid')
try:
    if mode == 'template':
        run_dir.mkdir(mode=0o700)
        build_template()
    else:
        for i in range(1, repeats+1):
            for attempt in range(4):
                try:
                    measure(i, attempt)
                    break
                except SetupFailed:
                    if attempt == 3:
                        raise
                    note(f'run {i}: probe setup was refused; retrying with a fresh copy')
except BaseException:
    stopped.touch()
    raise
finally:
    for name in list(services):
        stop(name)
    clear_run()
