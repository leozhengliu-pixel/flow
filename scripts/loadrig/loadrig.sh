#!/bin/bash
# Seed a realistic workspace, start Flow in a target topology, and report on
# a mixed workload.
#
#   scripts/loadrig/loadrig.sh build                      build bin/flow-server and bin/loadrig.test (-tags loadtest)
#   scripts/loadrig/loadrig.sh seed  <sqlite|pg2|mysql2>   seed one workspace (SCALE=1, 10, ...) and keep it as the seed copy
#   scripts/loadrig/loadrig.sh snapshot <sqlite|pg2|mysql2> <name> save the current seed as a reusable size snapshot
#   scripts/loadrig/loadrig.sh restore <sqlite|pg2|mysql2> <name> restore a host snapshot into the active database container
#   scripts/loadrig/loadrig.sh start <sqlite|pg2|mysql2>  start the replicas on a fresh copy of the seed
#   scripts/loadrig/loadrig.sh start <pg2|mysql2> --project-split-4   offline phase 4 on the disposable clone only
#   scripts/loadrig/loadrig.sh start <pg2|mysql2> --project-split-5   compact and verify the disposable clone for final runs
#   scripts/loadrig/loadrig.sh drive <label> [--backlog]   drive the replicas, optionally sampling post-commit jobs
#   scripts/loadrig/loadrig.sh stop                        stop the replicas (by PID)
#   scripts/loadrig/loadrig.sh archive <label>             copy and gzip replica logs for a finished run
#   scripts/loadrig/loadrig.sh gate <out.md> [--backlog] <run.json>...  judge drive reports against the single-workspace gate (medians
#                                                          per scenario; a label's "-rN" suffix names the repetition).
#                                                          Writes the report and exits nonzero if failed or incomplete.
#   Use --backlog on both drive and gate to require complete samples. Pending jobs are reported separately.
#   scripts/loadrig/loadrig.sh smoke                       build, seed 1x and run a short workload, then clean up
#   scripts/loadrig/loadrig.sh down                        stop everything the rig started and remove its containers and data
#
# Topologies: sqlite = one replica on SQLite; pg2 = two replicas on PostgreSQL (container loadrig-pg) with Redis
# coordination (container loadrig-redis when the redis:7-alpine image is present, else an in-memory Redis process);
# mysql2 = two replicas on MySQL 8.4 (container loadrig-mysql from the local mysql:8.4 image, 1.5 GiB) with the same
# Redis coordination. Each start copies the selected seed snapshot into a fresh run database inside the container.
#
# Settings (environment): LOADRIG_HOME (~/.flow-local/live/loadrig), LOADRIG_PORT_BASE (47610), SCALE (1), VUS (10), DURATION (60s), WARMUP (5s),
# LOADRIG_API_PORT (port base, +1 for the second replica), LOADRIG_METRIC_PORT (port base+10), THINK (300ms), STREAMS (VUS/2), MIX (op=weight,...: only the listed ops run; a leading "default," keeps the other default weights), MODEL (fake|proxy|off; fake = local fake model, proxy = the
# shared 127.0.0.1:8787 proxy, deepseek-v4.1-flash), AGENT_EVERY (20s), AGENT_MAX (0 = no cap; proxy defaults to 6),
# FLOW_LOADRIG_SEARCH_QUERY (optional fixed search URL query), FLOW_LOADRIG_SYNC_REPLAY_AFTER (optional fixed cursor for single-transaction sync reads),
# FLOW_LOADRIG_ROTATE_READS (on rotates reads across replicas),
# GOMAXPROCS_REPLICA (4), GOMEMLIMIT_REPLICA (1536MiB), MAX_LOAD (20: refuse to start above this load average),
# LOADRIG_MYSQL_MEMORY (1536m, Docker's memory limit for MySQL), LOADRIG_MYSQL_ARGS (extra mysqld options, last wins),
# LOADRIG_PG_MEMORY (1g, the same for PostgreSQL), FLOW_LOADRIG_FIRST_BYTE (on also reports GETs' first byte as "<op>@ttfb"), LOADRIG_CONTAINER_PREFIX (loadrig), LOADRIG_REPLICAS (mysql2 only: 1 runs a single replica),
# KEEP (1 keeps data after smoke), LOADRIG_ALLOW_PULL (1 allows pulling a missing image), EXTRA_ENV ("NAME=value ..."
# added to every replica).
# For a constrained 1500m MySQL rig, set before restore and every start:
#   export LOADRIG_MYSQL_MEMORY=1500m
#   export LOADRIG_MYSQL_ARGS="--innodb-buffer-pool-size=192M --performance-schema=OFF --table-open-cache=128 --innodb-log-buffer-size=16M --temptable-max-ram=64M --innodb-ft-total-cache-size=32M --innodb-ft-cache-size=1600000"
#   export EXTRA_ENV="FLOW_DATABASE_MAX_OPEN_CONNS=2"
# Each replica then admits up to two concurrent full-text queries through
# its main pool. Pool waits count toward the unchanged request timeout.
# LOADRIG_PROBES=1 on start adds one fake chat provider to the fresh run DB and reserves
# four of the drive's VUs for delivery health, derived reads and access changes.
# Use it on the realtime mix with two replicas, fixed routing and a fresh start per drive.
# LOADRIG_DATA_ROOT selects a per-size seed and fixture directory while retaining one shared runtime home.
# LOADRIG_SEED_DB selects a database snapshot created by the snapshot command.
# Reports: $LOADRIG_HOME/reports/<label>.{md,json}, <label>.replica-*.log.gz,
# seed-<topology>.json.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
HOME_DIR="${LOADRIG_HOME:-$HOME/.flow-local/live/loadrig}"
BIN="$HOME_DIR/bin"
RUN="$HOME_DIR/run"
DATA="${LOADRIG_DATA_ROOT:-$HOME_DIR/data}"
REPORTS="$HOME_DIR/reports"
HEAVY="$HOME/.flow-local/heavy.sh"
# LOADRIG_PORT_BASE moves every port (API base+0/1, metrics base+10/11, model base+81, Redis base+82,
# PostgreSQL base+23) so two rigs (each with its own LOADRIG_HOME) can run side by side; LOADRIG_API_PORT,
# LOADRIG_METRIC_PORT and the other LOADRIG_*_PORT settings override single ports.
PORT_BASE="${LOADRIG_PORT_BASE:-47610}"
PG_PORT="${LOADRIG_PG_PORT:-$((PORT_BASE + 23))}"
MYSQL_PORT="${LOADRIG_MYSQL_PORT:-$((PORT_BASE + 24))}"
REDIS_PORT="${LOADRIG_REDIS_PORT:-$((PORT_BASE + 82))}"
MODEL_PORT="${LOADRIG_MODEL_PORT:-$((PORT_BASE + 81))}"
API_PORT="${LOADRIG_API_PORT:-$PORT_BASE}"
METRIC_PORT="${LOADRIG_METRIC_PORT:-$((PORT_BASE + 10))}"
API_PORTS=("$API_PORT" "$((API_PORT + 1))")
METRIC_PORTS=("$METRIC_PORT" "$((METRIC_PORT + 1))")
CONTAINER_PREFIX="${LOADRIG_CONTAINER_PREFIX:-loadrig}"
PG_CONTAINER="$CONTAINER_PREFIX-pg"
MYSQL_CONTAINER="$CONTAINER_PREFIX-mysql"
REDIS_CONTAINER="$CONTAINER_PREFIX-redis"
MAX_LOAD="${MAX_LOAD:-20}"
mkdir -p "$BIN" "$RUN" "$DATA" "$REPORTS"
chmod 700 "$HOME_DIR"

# The connector secret key seals webhook signing secrets; seed and replicas share it. Generated once, never printed.
if [ ! -f "$HOME_DIR/secrets.env" ]; then
  (umask 077; printf 'FLOW_CONNECTOR_SECRET_KEY=%s\n' "$(openssl rand -base64 32)" > "$HOME_DIR/secrets.env")
fi
set -a; . "$HOME_DIR/secrets.env"; set +a

log() { printf '[loadrig %s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

host_load() { uptime | sed -E 's/.*load averages?: *//' | awk '{print $1}' | tr -d ,; }

check_load() {
  local load
  load=$(host_load)
  log "load average $load (limit $MAX_LOAD)"
  awk -v l="$load" -v m="$MAX_LOAD" 'BEGIN{exit !(l>m)}' && die "load average $load is above $MAX_LOAD; not starting"
  return 0
}

# Recheck after the heavy.sh queue, where the runner's first sample can be stale.
wait_for_capacity_load() {
  [ -n "${LOADRIG_CAPACITY_WAIT_SECONDS:-}" ] || return 0
  local load started=$SECONDS
  while true; do
    load=$(host_load)
    if awk -v l="$load" 'BEGIN{exit !(l ~ /^[0-9]+([.][0-9]+)?$/ && l<8)}'; then return 0; fi
    if [ $((SECONDS - started)) -ge "$LOADRIG_CAPACITY_WAIT_SECONDS" ]; then
      log "capacity admission timeout observed=${load:-unknown} waited=$((SECONDS - started))"
      exit 75
    fi
    sleep 1
  done
}

port_free() { ! lsof -nP -iTCP:"$1" -sTCP:LISTEN >/dev/null 2>&1; }

# A stale PID can belong to a different process. Check the command from
# this rig's bin directory and its role before reusing or signalling it.
rig_process() {
  local file=$1 pid=$2 command
  [[ "$pid" =~ ^[1-9][0-9]{0,8}$ && "$pid" != 1 ]] || return 1
  command=$(ps -ww -p "$pid" -o command= 2>/dev/null) || return 1
  case "$file" in
    "$RUN"/replica-[01].pid) [ "$command" = "$BIN/flow-server" ] ;;
    "$RUN/model.pid") [ "$command" = "$BIN/loadrig.test -test.run ^TestLoadRigFakeModel$ -test.v -test.timeout 24h" ] ;;
    "$RUN/redis.pid") [ "$command" = "$BIN/loadrig.test -test.run ^TestLoadRigRedis$ -test.timeout 24h" ] ;;
    *) return 1 ;;
  esac
}

stop_pid() {
  local file="$1" pid
  [ -f "$file" ] || return 0
  pid=$(cat "$file")
  if rig_process "$file" "$pid"; then
    kill -TERM "$pid" 2>/dev/null || true
    for _ in $(seq 1 40); do kill -0 "$pid" 2>/dev/null || break; sleep 0.5; done
    if rig_process "$file" "$pid"; then
      log "PID $pid did not stop; sending KILL"
      kill -KILL "$pid" 2>/dev/null || true
    fi
  else
    log "ignoring stale or unverified PID file $file"
  fi
  rm -f "$file"
}

cmd_build() {
  log "building flow-server and loadrig.test (-tags loadtest) through heavy.sh"
  (cd "$ROOT/api" && "$HEAVY" go build -tags loadtest -o "$BIN/flow-server" ./cmd/server)
  (cd "$ROOT/api" && "$HEAVY" go test -p 1 -tags loadtest -c -o "$BIN/loadrig.test" ./cmd/server)
  git -C "$ROOT" rev-parse --short HEAD > "$BIN/commit"
}

ensure_built() { [ -x "$BIN/flow-server" ] && [ -x "$BIN/loadrig.test" ] || cmd_build; }

# ---- PostgreSQL and Redis -------------------------------------------------------------------------------------------
pg_secret() {
  if [ ! -f "$HOME_DIR/pg.env" ]; then
    umask 077
    printf 'POSTGRES_USER=flow\nPOSTGRES_PASSWORD=%s\nPOSTGRES_DB=flow_seed\n' "$(openssl rand -hex 16)" > "$HOME_DIR/pg.env"
  fi
}

pg_url() { # database name -> URL (never printed)
  local password
  password=$(sed -n 's/^POSTGRES_PASSWORD=//p' "$HOME_DIR/pg.env")
  printf 'postgres://flow:%s@127.0.0.1:%s/%s?sslmode=disable' "$password" "$PG_PORT" "$1"
}

pg_up() {
  pg_secret
  if docker container inspect --format '{{.State.Running}}' "$PG_CONTAINER" 2>/dev/null | grep -qx true; then return 0; fi
  if docker container inspect "$PG_CONTAINER" >/dev/null 2>&1; then
    log "starting existing container $PG_CONTAINER"
    docker start "$PG_CONTAINER" >/dev/null
    for _ in $(seq 1 60); do
      docker exec "$PG_CONTAINER" pg_isready -h 127.0.0.1 -U flow -d flow_seed >/dev/null 2>&1 && return 0
      sleep 1
    done
    die "$PG_CONTAINER did not become ready after restart"
  fi
  docker image inspect postgres:17-alpine >/dev/null 2>&1 || [ "${LOADRIG_ALLOW_PULL:-0}" = 1 ] || die "postgres:17-alpine is not present locally (LOADRIG_ALLOW_PULL=1 to pull it)"
  port_free "$PG_PORT" || die "port $PG_PORT is in use"
  log "starting container $PG_CONTAINER (postgres:17-alpine, memory limit ${LOADRIG_PG_MEMORY:-1g})"
  docker run -d --name "$PG_CONTAINER" --memory "${LOADRIG_PG_MEMORY:-1g}" --env-file "$HOME_DIR/pg.env" -p "127.0.0.1:$PG_PORT:5432" postgres:17-alpine \
    -c max_connections=200 -c shared_buffers=256MB -c synchronous_commit=off >/dev/null
  for _ in $(seq 1 60); do
    docker exec "$PG_CONTAINER" pg_isready -h 127.0.0.1 -U flow -d flow_seed >/dev/null 2>&1 && return 0
    sleep 1
  done
  die "$PG_CONTAINER did not become ready"
}

pg_sql() { docker exec "$PG_CONTAINER" psql -v ON_ERROR_STOP=1 -q -U flow -d postgres -c "$1" >/dev/null; }

# A snapshot database has no planner statistics: pg_dump does not carry them,
# and a freshly seeded one has rarely been analyzed yet. Each run database is
# a TEMPLATE copy of it and a 20 s run ends before autovacuum analyzes that
# copy, so without this every run plans against empty statistics (for example
# a sequential ILIKE over every search document instead of the trigram index).
pg_analyze() {
  docker exec "$PG_CONTAINER" psql -v ON_ERROR_STOP=1 -q -U flow -d "$1" -c ANALYZE >/dev/null ||
    die "analyzing PostgreSQL database $1 failed"
}

# ---- MySQL ----------------------------------------------------------------------------------------------------------
mysql_secret() {
  if [ ! -f "$HOME_DIR/mysql.env" ]; then
    umask 077
    printf 'MYSQL_ROOT_PASSWORD=%s\nMYSQL_USER=flow\nMYSQL_PASSWORD=%s\n' "$(openssl rand -hex 16)" "$(openssl rand -hex 16)" > "$HOME_DIR/mysql.env"
  fi
}

mysql_url() { # database name -> URL (never printed)
  local password
  password=$(sed -n 's/^MYSQL_PASSWORD=//p' "$HOME_DIR/mysql.env")
  printf 'mysql://flow:%s@127.0.0.1:%s/%s' "$password" "$MYSQL_PORT" "$1"
}

# mysql_root runs a command as the MySQL root user. Pass -i to forward SQL from the host.
mysql_root() {
  local stdin=()
  if [ "$1" = -i ]; then
    stdin=(-i)
    shift
  fi
  docker exec ${stdin[@]+"${stdin[@]}"} -e MYSQL_PWD="$(sed -n 's/^MYSQL_ROOT_PASSWORD=//p' "$HOME_DIR/mysql.env")" "$MYSQL_CONTAINER" "$@"
}

mysql_sql() { mysql_root mysql -uroot -e "$1" >/dev/null; }

mysql_up() {
  mysql_secret
  if docker container inspect --format '{{.State.Running}}' "$MYSQL_CONTAINER" 2>/dev/null | grep -qx true; then return 0; fi
  if docker container inspect "$MYSQL_CONTAINER" >/dev/null 2>&1; then
    log "starting existing container $MYSQL_CONTAINER"
    docker start "$MYSQL_CONTAINER" >/dev/null
    for _ in $(seq 1 90); do
      mysql_root mysql -h127.0.0.1 -uroot -Nse 'SELECT 1' >/dev/null 2>&1 && return 0
      sleep 1
    done
    die "$MYSQL_CONTAINER did not become ready after restart"
  fi
  docker image inspect mysql:8.4 >/dev/null 2>&1 || [ "${LOADRIG_ALLOW_PULL:-0}" = 1 ] || die "mysql:8.4 is not present locally (LOADRIG_ALLOW_PULL=1 to pull it)"
  port_free "$MYSQL_PORT" || die "port $MYSQL_PORT is in use"
  local memory="${LOADRIG_MYSQL_MEMORY:-1536m}"
  log "starting container $MYSQL_CONTAINER (mysql:8.4, memory limit $memory)"
  # No binary log (a single server; triggers need no extra privilege) and a group-commit log flush, as pg2 runs with
  # synchronous_commit=off.
  # LOADRIG_MYSQL_ARGS (space-separated mysqld options) come last, so they override these.
  # shellcheck disable=SC2086
  docker run -d --name "$MYSQL_CONTAINER" --memory "$memory" --env-file "$HOME_DIR/mysql.env" -p "127.0.0.1:$MYSQL_PORT:3306" mysql:8.4 \
    --skip-log-bin --innodb-buffer-pool-size=768M --innodb-flush-log-at-trx-commit=2 --max-connections=300 \
    --max-allowed-packet=256M ${LOADRIG_MYSQL_ARGS:-} >/dev/null
  for _ in $(seq 1 90); do
    mysql_root mysql -h127.0.0.1 -uroot -Nse 'SELECT 1' >/dev/null 2>&1 && return 0
    sleep 1
  done
  die "$MYSQL_CONTAINER did not become ready"
}

# mysql_database recreates database name (empty) for the flow user.
mysql_database() {
  mysql_sql "DROP DATABASE IF EXISTS $1; CREATE DATABASE $1 CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci; GRANT ALL PRIVILEGES ON $1.* TO 'flow'@'%'; FLUSH PRIVILEGES"
}

# mysql_copy streams a dump into an empty database and checks both exit codes inside the container.
mysql_copy() {
  mysql_root bash -o pipefail -c \
    'mysqldump -uroot --single-transaction --quick --triggers --routines --skip-lock-tables "$1" | mysql -uroot "$2"' _ "$1" "$2"
}

# A Docker port mapping can work without a visible host listener. Probe
# the same endpoint as the replicas, including when reusing a running Redis.
redis_ping() (
  local reply
  exec 3<>"/dev/tcp/127.0.0.1/$REDIS_PORT" || return 1
  printf '*1\r\n$4\r\nPING\r\n' >&3 || return 1
  IFS= read -r -t 1 -n 7 reply <&3 && [ "$reply" = $'+PONG\r' ]
)

redis_ready() {
  local deadline=$((SECONDS + 15))
  for _ in $(seq 1 30); do
    [ "$SECONDS" -lt "$deadline" ] || break
    redis_ping 2>/dev/null && return 0
    [ "$SECONDS" -lt "$deadline" ] || break
    sleep 0.5
  done
  die "Redis did not reply to PING"
}

redis_up() {
  if [ -f "$RUN/redis.pid" ] && rig_process "$RUN/redis.pid" "$(cat "$RUN/redis.pid")"; then
    redis_ready
    return
  fi
  if docker container inspect --format '{{.State.Running}}' "$REDIS_CONTAINER" 2>/dev/null | grep -qx true; then
    redis_ready
    return
  fi
  if docker container inspect "$REDIS_CONTAINER" >/dev/null 2>&1; then
    log "starting existing container $REDIS_CONTAINER"
    docker start "$REDIS_CONTAINER" >/dev/null
  else
    port_free "$REDIS_PORT" || die "port $REDIS_PORT is in use"
    if docker image inspect redis:7-alpine >/dev/null 2>&1 || [ "${LOADRIG_ALLOW_PULL:-0}" = 1 ]; then
      log "starting container $REDIS_CONTAINER (redis:7-alpine, 256 MiB)"
      docker run -d --name "$REDIS_CONTAINER" --memory 256m -p "127.0.0.1:$REDIS_PORT:6379" redis:7-alpine >/dev/null
      echo docker > "$RUN/redis.kind"
    else
      log "redis:7-alpine is not present locally: using the in-memory Redis process (miniredis)"
      FLOW_LOADRIG_REDIS_ADDR="127.0.0.1:$REDIS_PORT" "$BIN/loadrig.test" -test.run '^TestLoadRigRedis$' -test.timeout 24h >"$RUN/redis.log" 2>&1 &
      echo $! > "$RUN/redis.pid"
      echo miniredis > "$RUN/redis.kind"
    fi
  fi
  redis_ready
}

model_up() {
  case "${MODEL:-fake}" in
    fake)
      if [ -f "$RUN/model.pid" ] && rig_process "$RUN/model.pid" "$(cat "$RUN/model.pid")"; then return 0; fi
      port_free "$MODEL_PORT" || die "port $MODEL_PORT is in use"
      FLOW_LOADRIG_FAKE_MODEL_ADDR="127.0.0.1:$MODEL_PORT" "$BIN/loadrig.test" -test.run '^TestLoadRigFakeModel$' -test.v -test.timeout 24h >"$RUN/model.log" 2>&1 &
      echo $! > "$RUN/model.pid"
      for _ in $(seq 1 30); do port_free "$MODEL_PORT" || return 0; sleep 0.3; done
      die "fake model did not start" ;;
    proxy) curl -s -m 3 -o /dev/null "http://127.0.0.1:8787/v1/models" || die "the shared model proxy on 127.0.0.1:8787 is not running (agents never start it)" ;;
    off) ;;
    *) die "MODEL must be fake, proxy or off" ;;
  esac
}

model_env() {
  case "${MODEL:-fake}" in
    fake) echo "FLOW_AGENT_ENABLED=true FLOW_AGENT_PROTOCOL=openai-chat-completions FLOW_AGENT_BASE_URL=http://127.0.0.1:$MODEL_PORT/v1 FLOW_AGENT_API_KEY=loadrig-fake FLOW_AGENT_MODEL=loadrig-fake" ;;
    proxy) echo "FLOW_AGENT_ENABLED=true FLOW_AGENT_PROTOCOL=openai-chat-completions FLOW_AGENT_BASE_URL=http://127.0.0.1:8787/v1 FLOW_AGENT_API_KEY=local-go-proxy FLOW_AGENT_MODEL=deepseek-v4.1-flash" ;;
    off) echo "FLOW_AGENT_ENABLED=false" ;;
  esac
}

# ---- Seed -----------------------------------------------------------------------------------------------------------
db_env() { # topology phase(seed|run) -> FLOW_DATABASE_* assignments
  case "$1" in
    sqlite) if [ "$2" = seed ]; then echo "FLOW_DATABASE_DRIVER=sqlite FLOW_DATABASE_PATH=$DATA/sqlite-seed/flow.db"; else echo "FLOW_DATABASE_DRIVER=sqlite FLOW_DATABASE_PATH=$RUN/sqlite/flow.db"; fi ;;
    pg2) if [ "$2" = seed ]; then echo "FLOW_DATABASE_DRIVER=postgres FLOW_DATABASE_URL=$(pg_url flow_seed)"; else echo "FLOW_DATABASE_DRIVER=postgres FLOW_DATABASE_URL=$(pg_url flow_run)"; fi ;;
    mysql2) if [ "$2" = seed ]; then echo "FLOW_DATABASE_DRIVER=mysql FLOW_DATABASE_URL=$(mysql_url flow_seed)"; else echo "FLOW_DATABASE_DRIVER=mysql FLOW_DATABASE_URL=$(mysql_url flow_run)"; fi ;;
    *) die "topology must be sqlite, pg2 or mysql2" ;;
  esac
}

cmd_seed() {
  local topology="$1" scale="${SCALE:-1}"
  ensure_built
  check_load
  if [ "$topology" = pg2 ]; then
    pg_up
    pg_sql "DROP DATABASE IF EXISTS flow_run" ; pg_sql "DROP DATABASE IF EXISTS flow_seed" ; pg_sql "CREATE DATABASE flow_seed"
  elif [ "$topology" = mysql2 ]; then
    mysql_up
    mysql_sql "DROP DATABASE IF EXISTS flow_run"; mysql_database flow_seed
  else
    rm -rf "$DATA/sqlite-seed"; mkdir -p "$DATA/sqlite-seed"
  fi
  mkdir -p "$DATA/$topology-out"
  rm -f "$DATA/$topology-out/fixture.json" "$DATA/$topology-out/seed.json"
  log "seeding $topology at scale $scale"
  # shellcheck disable=SC2046
  (cd "$HOME_DIR" && env $(db_env "$topology" seed) FLOW_LOADRIG_SEED=1 FLOW_LOADRIG_OUT="$DATA/$topology-out" FLOW_LOADRIG_SCALE="$scale" \
    FLOW_WORKSPACE_TUTORIAL=off \
    GOMAXPROCS="${GOMAXPROCS_SEED:-4}" GOMEMLIMIT="${GOMEMLIMIT_SEED:-3GiB}" \
    "$BIN/loadrig.test" -test.run '^TestLoadRigSeed$' -test.v -test.timeout 4h) 2>&1 | tee "$REPORTS/seed-$topology.log" | grep -E '^(=== RUN|--- |\s+loadrig_seed_test.go|PASS|FAIL|ok|panic)' | cut -c1-300 >&2 || die "seed failed"
  grep -q '^--- PASS: TestLoadRigSeed ' "$REPORTS/seed-$topology.log" || die "seed did not pass"
  [ -s "$DATA/$topology-out/fixture.json" ] && [ -s "$DATA/$topology-out/seed.json" ] || die "seed output missing"
  cp "$DATA/$topology-out/seed.json" "$REPORTS/seed-$topology.json"
  log "seed report: $REPORTS/seed-$topology.json"
}

cmd_snapshot() {
  local topology="$1" name="$2"
  case "$name" in
    ''|*[!A-Za-z0-9_]*)
      die "snapshot name must contain only letters, numbers and underscores" ;;
  esac
  [ -f "$DATA/$topology-out/fixture.json" ] || die "seed $topology first"
  if [ "$topology" = pg2 ]; then
    pg_up
    pg_sql "DROP DATABASE IF EXISTS $name"
    pg_sql "CREATE DATABASE $name TEMPLATE flow_seed"
    pg_analyze "$name"
    mkdir -p "$DATA/snapshots"
    local dump="$DATA/snapshots/$name.sql.gz"
    local temp="$dump.tmp.$$"
    docker exec "$PG_CONTAINER" pg_dump -U flow -d "$name" | gzip -c > "$temp"
    mv "$temp" "$dump"
  elif [ "$topology" = mysql2 ]; then
    mysql_up
    mysql_database "$name"
    mysql_copy flow_seed "$name" || die "creating the MySQL snapshot failed"
    mkdir -p "$DATA/snapshots"
    local dump="$DATA/snapshots/$name.sql.gz"
    local temp="$dump.tmp.$$"
    if ! mysql_root bash -o pipefail -c \
      'mysqldump -uroot --single-transaction --quick --triggers --routines --skip-lock-tables "$1" | gzip -c' _ "$name" > "$temp"; then
      rm -f "$temp"
      die "writing the MySQL snapshot failed"
    fi
    mv "$temp" "$dump"
  else
    rm -rf "$DATA/sqlite-$name"
    cp -R "$DATA/sqlite-seed" "$DATA/sqlite-$name"
  fi
  printf '%s\n' "$name" > "$DATA/$topology-out/snapshot-name"
  log "snapshot $name ready for $topology"
}

cmd_restore() {
  local topology="$1" name="$2"
  [ -f "$DATA/$topology-out/fixture.json" ] || die "seed fixture for $topology is missing"
  if [ "$topology" = pg2 ]; then
    local dump="$DATA/snapshots/$name.sql.gz"
    [ -f "$dump" ] || dump="$DATA/snapshots/$name.sql"
    [ -f "$dump" ] || die "PostgreSQL snapshot for $name is missing"
    pg_up
    pg_sql "DROP DATABASE IF EXISTS $name"
    pg_sql "CREATE DATABASE $name"
    if [[ "$dump" == *.gz ]]; then
      local pipe_status gzip_status psql_status
      set +e
      gzip -dc "$dump" | docker exec -i "$PG_CONTAINER" psql -v ON_ERROR_STOP=1 -q -U flow -d "$name" >/dev/null
      pipe_status=( "${PIPESTATUS[@]}" )
      gzip_status="${pipe_status[0]}"
      psql_status="${pipe_status[1]}"
      set -e
      [ "$psql_status" -eq 0 ] || die "restoring the PostgreSQL snapshot failed"
      [ "$gzip_status" -eq 0 ] || [ "$gzip_status" -eq 141 ] ||
        die "reading the PostgreSQL snapshot failed"
    else
      docker exec -i "$PG_CONTAINER" psql -v ON_ERROR_STOP=1 -q -U flow -d "$name" < "$dump" >/dev/null
    fi
    pg_analyze "$name"
  elif [ "$topology" = mysql2 ]; then
    local dump="$DATA/snapshots/$name.sql.gz"
    [ -f "$dump" ] || dump="$DATA/snapshots/$name.sql"
    [ -f "$dump" ] || die "MySQL snapshot for $name is missing"
    mysql_up
    mysql_database "$name"
    if [[ "$dump" == *.gz ]]; then
      gzip -dc "$dump" | mysql_root -i mysql -uroot "$name" >/dev/null ||
        die "restoring the MySQL snapshot failed"
    else
      mysql_root -i mysql -uroot "$name" < "$dump" >/dev/null ||
        die "restoring the MySQL snapshot failed"
    fi
  else
    [ -d "$DATA/sqlite-$name" ] || die "SQLite snapshot $DATA/sqlite-$name is missing"
  fi
  printf '%s\n' "$name" > "$DATA/$topology-out/snapshot-name"
  log "restored snapshot $name for $topology"
}

# ---- Replicas -------------------------------------------------------------------------------------------------------
check_project_split_start() {
  local topology="$1" seed="$2" file port sessions
  [[ "$topology" == pg2 || "$topology" == mysql2 ]] || die "project split requires pg2 or mysql2"
  [ "${LOADRIG_REPLICAS:-2}" = 2 ] || die "project split requires two replicas"
  [[ "$seed" =~ ^[a-zA-Z_][a-zA-Z0-9_]{0,62}$ && "$seed" != [fF][lL][oO][wW]_[rR][uU][nN] ]] || die "invalid project split seed"
  case " ${EXTRA_ENV:-} " in
    *FLOW_DATABASE_URL=*|*FLOW_DATABASE_DRIVER=*|*FLOW_DATABASE_PATH=*|*FLOW_HTTP_ADDR=*)
      die "project split requires rig-managed database and listener addresses" ;;
  esac
  for file in "$RUN"/replica-*.pid "$RUN/current.env"; do
    [ ! -e "$file" ] || die "stop the rig before preparing project split"
  done
  for port in "${API_PORTS[@]}"; do
    if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
      die "replica port $port is occupied"
    fi
  done
  if [ "$topology" = pg2 ]; then
    pg_up
    sessions=$(docker exec "$PG_CONTAINER" psql -U flow -d postgres -Atc "SELECT COUNT(*) FROM pg_stat_activity WHERE datname='flow_run' AND backend_type='client backend'")
  else
    mysql_up
    sessions=$(mysql_root mysql -uroot -Nse "SELECT COUNT(*) FROM information_schema.processlist WHERE db='flow_run'")
  fi
  [ "$sessions" = 0 ] || die "existing flow_run still has connections"
}

prepare_project_split() {
  local topology="$1" phase="$2" marker sql log_file="$RUN/project-split-$2.log"
  marker=$(openssl rand -hex 16)
  sql="CREATE TABLE loadrig_project_clone (id INTEGER PRIMARY KEY, marker VARCHAR(32) NOT NULL); INSERT INTO loadrig_project_clone VALUES (1,'$marker')"
  if [ "$topology" = pg2 ]; then
    docker exec "$PG_CONTAINER" psql -v ON_ERROR_STOP=1 -q -U flow -d flow_run -c "$sql" >/dev/null
  else
    mysql_root mysql -uroot flow_run -e "$sql" >/dev/null
  fi
  # The harness checks the actual DB and clone marker before opening a serving pool.
  # shellcheck disable=SC2046,SC2086
  (cd "$HOME_DIR" && env ${EXTRA_ENV:-} $(db_env "$topology" run) FLOW_LOADRIG_FIXTURE="$DATA/$topology-out/fixture.json" \
    FLOW_WORKSPACE_TUTORIAL=off GOMAXPROCS=2 GOMEMLIMIT="${GOMEMLIMIT_REPLICA-1536MiB}" \
    "$BIN/loadrig.test" -test.run '^TestLoadRigPrepareProjectSplit$' -test.v -test.timeout 20m \
    -loadrig.project-marker="$marker" -loadrig.project-phase="$phase" -loadrig.project-port="$API_PORT") 2>&1 | tail -c 1000000 > "$log_file" || die "project split failed, see $log_file"
  grep -q '^--- PASS: TestLoadRigPrepareProjectSplit ' "$log_file" && grep -q "project split phase=$phase catalog=ready" "$log_file" || die "missing project split confirmation"
  if [ "$topology" = pg2 ]; then
    docker exec "$PG_CONTAINER" psql -v ON_ERROR_STOP=1 -q -U flow -d flow_run -c "DROP TABLE loadrig_project_clone" >/dev/null
  else
    mysql_root mysql -uroot flow_run -e "DROP TABLE loadrig_project_clone" >/dev/null
  fi
  log "verified project split phase $phase on $topology"
}

# One read outside the timed workload. A complete collection alone does not
# prove the summary writer took its shared path. Count only that path's shards.
project_split_revision() {
  local topology="$1" phase="$2" sql sample
  sql="SELECT CONCAT(p.phase,':',(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r
                WHERE r.workspace_key=w.workspace_key AND r.kind='projects_catalog'))
         FROM workspace_states w JOIN project_split_state p ON p.workspace_id=w.workspace_id
         JOIN metadata_catalog_collections c ON c.workspace_key=w.workspace_key
        WHERE w.workspace_key='test-workspace' AND p.checkpoint='' AND c.field='projects'
          AND c.phase=2 AND c.omissions=0 AND c.revision<>''"
  case "$topology" in
    pg2) sample=$(docker exec "$PG_CONTAINER" psql -v ON_ERROR_STOP=1 -Atq -U flow -d flow_run -c "$sql") || return 1 ;;
    mysql2) sample=$(mysql_root mysql -uroot -Nse "$sql" flow_run) || return 1 ;;
    *) return 1 ;;
  esac
  [[ "$sample" =~ ^[45]:(0|[1-9][0-9]{0,17})$ ]] || return 1
  if [ "${sample%%:*}" != "$phase" ]; then
    log "project split phase mismatch, observed ${sample%%:*}, expected $phase"
    return 1
  fi
  printf '%s\n' "${sample#*:}"
}

cmd_start() {
  local topology="$1" replicas=1 split=""
  local seed_db="${LOADRIG_SEED_DB:-flow_seed}"
  [ "$#" -le 2 ] || die "only one start option is allowed"
  case "${2:-}" in
    '') ;;
    --project-split-4|--project-split-5) split="${2##*-}" ;;
    *) die "unknown start option" ;;
  esac
  ensure_built
  wait_for_capacity_load
  check_load
  [ -f "$DATA/$topology-out/fixture.json" ] || die "seed $topology first"
  if [ -n "$split" ]; then check_project_split_start "$topology" "$seed_db"; fi
  cmd_stop
  model_up
  if [ "$topology" = pg2 ]; then
    replicas=2
    pg_up; redis_up
    pg_sql "DROP DATABASE IF EXISTS flow_run"; pg_sql "CREATE DATABASE flow_run TEMPLATE $seed_db"
  elif [ "$topology" = mysql2 ]; then
    replicas=2
    mysql_up; [ "${LOADRIG_REPLICAS:-2}" = 1 ] || redis_up
    mysql_database flow_run
    mysql_copy "$seed_db" flow_run || die "copying the MySQL seed failed"
    # LOADRIG_REPLICAS=1 runs one MySQL replica without Redis coordination.
    [ "${LOADRIG_REPLICAS:-2}" = 1 ] && replicas=1
  else
    rm -rf "$RUN/sqlite"; mkdir -p "$RUN/sqlite"
    local sqlite_seed_dir="$DATA/sqlite-seed"
    [ -n "${LOADRIG_SEED_DB:-}" ] && sqlite_seed_dir="$DATA/sqlite-$seed_db"
    for file in "$sqlite_seed_dir"/flow.db*; do cp -c "$file" "$RUN/sqlite/" 2>/dev/null || cp "$file" "$RUN/sqlite/"; done
  fi
  local probes=false
  if [ "${LOADRIG_PROBES:-0}" = 1 ]; then
    [ "$replicas" = 2 ] || die "probes require two replicas"
    # The seed and saved snapshot stay untouched. Reject a reused run database.
    # shellcheck disable=SC2046
    (cd "$HOME_DIR" && env $(db_env "$topology" run) FLOW_LOADRIG_FIXTURE="$DATA/$topology-out/fixture.json" \
      FLOW_WORKSPACE_TUTORIAL=off GOMAXPROCS="${GOMAXPROCS_SEED:-2}" \
      "$BIN/loadrig.test" -test.run '^TestLoadRigPrepareProbes$' -loadrig.probes -test.v) 2>&1 | tail -c 1000000 > "$RUN/probes.log" || die "probe setup failed"
    grep -q '^--- PASS: TestLoadRigPrepareProbes ' "$RUN/probes.log" || die "probes were not installed"
    probes=true
  fi
  if [ -n "$split" ]; then prepare_project_split "$topology" "$split"; fi
  local redis_env="FLOW_REDIS_MODE=disabled"
  [ "$replicas" = 2 ] && redis_env="FLOW_REDIS_MODE=standalone FLOW_REDIS_ADDRS=127.0.0.1:$REDIS_PORT FLOW_REDIS_PREFIX=loadrig"
  local bases="" metrics="" pids="" pid
  for index in $(seq 0 $((replicas - 1))); do
    local port=${API_PORTS[$index]} mport=${METRIC_PORTS[$index]}
    port_free "$port" || die "port $port is in use"
    mkdir -p "$RUN/uploads"
    # shellcheck disable=SC2046
    env $(db_env "$topology" run) $redis_env $(model_env) \
      FLOW_HTTP_ADDR="127.0.0.1:$port" FLOW_APP_URL="http://127.0.0.1:$port" FLOW_STORAGE_LOCAL_PATH="$RUN/uploads" \
      FLOW_WORKSPACE_TUTORIAL=off FLOW_LOADRIG_METRICS_ADDR="127.0.0.1:$mport" \
      GOMAXPROCS="${GOMAXPROCS_REPLICA:-4}" GOMEMLIMIT="${GOMEMLIMIT_REPLICA-1536MiB}" ${EXTRA_ENV:-} \
      "$BIN/flow-server" >"$RUN/replica-$index.log" 2>&1 &
    pid=$!
    echo "$pid" > "$RUN/replica-$index.pid"
    bases="$bases${bases:+,}http://127.0.0.1:$port"; metrics="$metrics${metrics:+,}http://127.0.0.1:$mport"; pids="$pids${pids:+,}$pid"
    local began=$SECONDS
    until curl -s -m 2 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/api/health" | grep -q 200; do
      kill -0 "$pid" 2>/dev/null || { tail -5 "$RUN/replica-$index.log" | cut -c1-300 >&2; die "replica $index exited during startup ($topology)"; }
      [ $((SECONDS - began)) -lt "${START_TIMEOUT:-600}" ] || die "replica $index did not become healthy"
      sleep 1
    done
    log "replica $index up in $((SECONDS - began))s (pid $pid, $topology, RSS $(ps -o rss= -p "$pid" | awk '{printf "%.0f MiB", $1/1024}'))"
    echo "$((SECONDS - began))" > "$RUN/replica-$index.startup"
  done
  if [ -n "$split" ]; then
    local startup_revision
    startup_revision=$(project_split_revision "$topology" "$split") || die "phase $split catalog unavailable after replica startup"
    log "replicas ready at phase $split, projects_catalog=$startup_revision"
  fi
  printf 'TOPOLOGY=%s\nBASES=%s\nMETRICS=%s\nPIDS=%s\n' "$topology" "$bases" "$metrics" "$pids" > "$RUN/current.env"
  printf 'PROBES=%s\n' "$probes" >> "$RUN/current.env"
  if [ -n "$split" ]; then printf 'PROJECT_SPLIT_PHASE=%s\n' "$split" >> "$RUN/current.env"; fi
}

cmd_stop() {
  for file in "$RUN"/replica-*.pid; do [ -e "$file" ] && stop_pid "$file"; done
  rm -f "$RUN/current.env"
}

archive_replica_logs() {
  local label="$1"
  [ -n "$label" ] || die "archive label is required"
  mkdir -p "$REPORTS"
  for index in 0 1; do
    local source="$RUN/replica-$index.log"
    local destination="$REPORTS/$label.replica-$index.log"
    if [ -f "$source" ]; then
      cp "$source" "$destination"
      gzip -f "$destination"
    fi
  done
}

cmd_archive() {
  archive_replica_logs "$1"
  log "archived replica logs for $1"
}

cmd_drive() {
  local label="$1" PROJECT_SPLIT_PHASE="" before after
  [ -f "$RUN/current.env" ] || die "start a topology first"
  # shellcheck disable=SC1091
  . "$RUN/current.env"
  wait_for_capacity_load
  check_load
  local agent_max="${AGENT_MAX:-0}"
  [ "${MODEL:-fake}" = proxy ] && agent_max="${AGENT_MAX:-6}"
  local phase_report="$REPORTS/$label.project-split-$PROJECT_SPLIT_PHASE.log"
  rm -f "$REPORTS/$label.md" "$REPORTS/$label.json" "$REPORTS/$label.project-split-4.log" "$REPORTS/$label.project-split-5.log"
  if [ -n "$PROJECT_SPLIT_PHASE" ]; then
    before=$(project_split_revision "$TOPOLOGY" "$PROJECT_SPLIT_PHASE") || die "phase $PROJECT_SPLIT_PHASE catalog unavailable before drive"
    printf 'topology=%s phase=%s catalog=ready projects_catalog_before=%s\n' "$TOPOLOGY" "$PROJECT_SPLIT_PHASE" "$before" > "$phase_report"
  fi
  local probe_arg="" backlog_arg="" drive_status=0
  if [ "${2:-}" = --backlog ]; then backlog_arg="-loadrig.backlog"; fi
  if [ "${PROBES:-false}" = true ]; then
    probe_arg="-loadrig.probes"
    echo 'PROBES=used' >> "$RUN/current.env"
  elif [ "${PROBES:-false}" = used ]; then
    die "start a fresh run database for the next probe drive"
  fi
  log "driving $label: ${VUS:-10} VUs for ${DURATION:-60s} on $TOPOLOGY"
  (cd "$HOME_DIR" && FLOW_LOADRIG_DRIVE=1 FLOW_LOADRIG_OUT="$REPORTS" FLOW_LOADRIG_LABEL="$label" FLOW_LOADRIG_FIXTURE="$DATA/$TOPOLOGY-out/fixture.json" \
    FLOW_LOADRIG_BASES="$BASES" FLOW_LOADRIG_METRICS="$METRICS" FLOW_LOADRIG_PIDS="$PIDS" FLOW_LOADRIG_TOPOLOGY="$TOPOLOGY" \
    FLOW_LOADRIG_VUS="${VUS:-10}" FLOW_LOADRIG_DURATION="${DURATION:-60s}" FLOW_LOADRIG_WARMUP="${WARMUP:-5s}" FLOW_LOADRIG_THINK="${THINK:-300ms}" \
    FLOW_LOADRIG_STREAMS="${STREAMS:-}" FLOW_LOADRIG_MIX="${MIX:-}" FLOW_LOADRIG_MODEL="${MODEL:-fake}" FLOW_LOADRIG_AGENT_EVERY="${AGENT_EVERY:-20s}" \
    FLOW_LOADRIG_AGENT_MAX="$agent_max" GOMAXPROCS="${GOMAXPROCS_DRIVER:-2}" \
    "$BIN/loadrig.test" -test.run '^TestLoadRigDrive$' $probe_arg $backlog_arg -test.v -test.timeout 6h) 2>&1 | tee "$REPORTS/$label.log" | grep -E '^(--- |\s+loadrig_drive_test.go|PASS|FAIL|panic)' | cut -c1-300 >&2 || drive_status=$?
  archive_replica_logs "$label"
  if [ -n "$PROJECT_SPLIT_PHASE" ]; then
    after=$(project_split_revision "$TOPOLOGY" "$PROJECT_SPLIT_PHASE") || die "phase $PROJECT_SPLIT_PHASE catalog unavailable after drive"
    [ "$after" -ge "$before" ] || die "projects_catalog revision regressed"
    printf 'projects_catalog_after=%s projects_catalog_delta=%s drive_status=%s\n' "$after" "$((after - before))" "$drive_status" >> "$phase_report"
    log "phase $PROJECT_SPLIT_PHASE projects_catalog delta=$((after - before)) (includes warmup)"
    if [ "$after" = "$before" ]; then log "no shared project catalog update observed"; fi
  fi
  [ "$drive_status" -eq 0 ] || die "drive $label failed (status $drive_status)"
  grep -q '^--- PASS: TestLoadRigDrive ' "$REPORTS/$label.log" || die "drive $label did not pass"
  [ -s "$REPORTS/$label.md" ] && [ -s "$REPORTS/$label.json" ] || die "drive $label produced an incomplete report"
  log "report: $REPORTS/$label.md"
}

cmd_compare() {
  FLOW_LOADRIG_COMPARE_A="$1" FLOW_LOADRIG_COMPARE_B="$2" FLOW_LOADRIG_COMPARE_OUT="$3" "$BIN/loadrig.test" -test.run '^TestLoadRigCompare$' >/dev/null
  log "comparison: $3"
}

cmd_gate() {
  local out=$1 backlog_arg=""
  shift
  if [ "${1:-}" = --backlog ]; then backlog_arg="-loadrig.backlog"; shift; fi
  [ "$#" -gt 0 ] || die "gate needs drive reports"
  "$BIN/loadrig.test" -test.run '^TestLoadRigGateSummary$' $backlog_arg -loadrig.gate-out "$out" \
    -loadrig.gate-title "${GATE_TITLE:-load rig gate}" -- "$@"
  log "gate: $out"
}

cmd_down() {
  cmd_stop
  stop_pid "$RUN/model.pid"
  stop_pid "$RUN/redis.pid"
  local name id
  for name in "$PG_CONTAINER" "$MYSQL_CONTAINER" "$REDIS_CONTAINER"; do
    if id=$(docker container inspect --format '{{.Id}}' "$name" 2>/dev/null); then
      docker rm -f -v "$id" >/dev/null
      log "removed container $name"
    fi
  done
  rm -f "$RUN/redis.kind"
}

cmd_clean() {
  cmd_down
  rm -rf "$RUN" "$DATA" "$HOME_DIR/pg.env" "$HOME_DIR/mysql.env" "$HOME_DIR/secrets.env"
  log "removed rig data (binaries and reports kept)"
}

cmd_smoke() {
  export VUS="${VUS:-6}" DURATION="${DURATION:-40s}" WARMUP="${WARMUP:-5s}" AGENT_EVERY="${AGENT_EVERY:-10s}" SCALE="${SCALE:-1}"
  trap 'cmd_down' EXIT
  ensure_built
  for topology in sqlite pg2; do
    cmd_seed "$topology"
    cmd_start "$topology"
    cmd_drive "smoke-$topology"
    cmd_stop
  done
  trap - EXIT
  if [ "${KEEP:-0}" = 1 ]; then cmd_down; else cmd_clean; fi
}

case "${1:-help}" in
  build) cmd_build ;;
  seed) cmd_seed "${2:?topology}" ;;
  start) shift; cmd_start "${1:?topology}" "${@:2}" ;;
  archive) cmd_archive "${2:?label}" ;;
  admitted) shift; wait_for_capacity_load; check_load; exec "$@" ;;
  drive) cmd_drive "${2:?label}" "${3:-}" ;;
  stop) cmd_stop; stop_pid "$RUN/model.pid" ;;
  snapshot) cmd_snapshot "${2:?topology}" "${3:?name}" ;;
  restore) cmd_restore "${2:?topology}" "${3:?name}" ;;
  compare) cmd_compare "${2:?a.json}" "${3:?b.json}" "${4:?out.md}" ;;
  gate) cmd_gate "${2:?out.md}" "${@:3}" ;;
  smoke) cmd_smoke ;;
  down) cmd_down ;;
  clean) cmd_clean ;;
  *) sed -n '2,29p' "$0" | sed 's/^# \{0,1\}//' ;;
esac
