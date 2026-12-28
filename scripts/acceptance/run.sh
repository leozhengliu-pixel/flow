#!/usr/bin/env bash
set -euo pipefail
umask 077

repo=$(cd "$(dirname "$0")/../.." && pwd -P)
cd "$repo"
profile=full
journey=all
dialects=(mysql postgres)
arms=(default true)
revision=origin/main
reuse_images=false
diagnostic_api=
diagnostic_image=
diagnostic_spool_bytes=
read_slots=
db_memory=2g
startup_interrupt=false
peer_refresh=false
while [[ $# -gt 0 ]]; do
  case "$1" in
    --profile) profile=${2:?profile}; shift ;;
    --journey) journey=${2:?journey}; shift ;;
    --db) dialects=("${2:?database}"); shift ;;
    --paged) arms=("${2:?build arm}"); shift ;;
    --revision) revision=${2:?revision}; shift ;;
    --reuse-images) reuse_images=true ;;
    --diagnostic-api) diagnostic_api=${2:?absolute binary path}; shift ;;
    --diagnostic-image) diagnostic_image=${2:?local image}; shift ;;
    --diagnostic-spool-bytes) diagnostic_spool_bytes=${2:?bytes}; shift ;;
    --read-slots) read_slots=${2:?slots}; shift ;;
    --memory) db_memory=${2:?database memory}; shift ;;
    --startup-interrupt) startup_interrupt=true ;;
    --peer-refresh) peer_refresh=true ;;
    --help)
      printf '%s\n' 'run.sh [--profile full|ci|authorization|budget|groups] [--db mysql|postgres] [--paged default|true]' \
        '       [--journey all|document-save|directory-budget|startup] [--memory 2g] [--startup-interrupt] [--peer-refresh]' \
        '       [--revision origin/main] [--reuse-images] [--diagnostic-api /tmp/flow-api]' \
        '       [--diagnostic-image local-image] [--diagnostic-spool-bytes bytes] [--read-slots slots]'
      exit 0 ;;
    *) printf 'Unknown option %s\n' "$1" >&2; exit 2 ;;
  esac
  shift
done
[[ $profile == full || $profile == ci || $profile == authorization || $profile == budget || $profile == groups ]] || exit 2
if [[ $profile == groups ]]; then
  [[ $journey == all ]] || exit 2
  # Each run starts with its own untouched selection and feed.
  if [[ ${#dialects[@]} == 2 ]]; then dialects=(mysql); fi
  if [[ ${#arms[@]} == 2 ]]; then arms=(true); fi
fi
[[ $journey == all || $journey == document-save || $journey == directory-budget || $journey == startup ]] || exit 2
[[ ( $profile != authorization && $profile != budget ) || $journey == all || $journey == directory-budget ]] || exit 2
[[ $db_memory =~ ^[1-9][0-9]*[mg]$ ]] || exit 2
if $startup_interrupt; then [[ $journey == startup ]] || exit 2; fi
fixture=$journey
if $peer_refresh; then
  [[ $profile == ci && $journey == all && ${dialects[*]} == mysql && ${arms[*]} == default && $(uname -s) == Linux ]] || exit 2
  fixture=refresh
fi
[[ -z $read_slots || $read_slots =~ ^[1-9][0-9]?$ ]] || exit 2
for dialect in "${dialects[@]}"; do [[ $dialect == mysql || $dialect == postgres ]] || exit 2; done
for arm in "${arms[@]}"; do [[ $arm == default || $arm == true ]] || exit 2; done
if [[ -n $diagnostic_api ]]; then
  [[ $diagnostic_api = /* && -f $diagnostic_api && -x $diagnostic_api ]] || exit 2
fi
if [[ -n $diagnostic_image ]]; then
  [[ -n $diagnostic_api && $journey == directory-budget ]] || exit 2
fi
if [[ -n $diagnostic_spool_bytes ]]; then
  [[ $diagnostic_spool_bytes =~ ^[1-9][0-9]{0,11}$ ]] || exit 2
fi

if [[ -z ${FLOW_HEAVY_HELD:-} && ${GITHUB_ACTIONS:-} != true ]]; then
  args=(--profile "$profile" --journey "$journey" --revision "$revision" --memory "$db_memory")
  if [[ ${#dialects[@]} == 1 ]]; then args+=(--db "${dialects[0]}"); fi
  if [[ ${#arms[@]} == 1 ]]; then args+=(--paged "${arms[0]}"); fi
  if $reuse_images; then args+=(--reuse-images); fi
  if [[ -n $diagnostic_api ]]; then args+=(--diagnostic-api "$diagnostic_api"); fi
  if [[ -n $diagnostic_image ]]; then args+=(--diagnostic-image "$diagnostic_image"); fi
  if [[ -n $diagnostic_spool_bytes ]]; then args+=(--diagnostic-spool-bytes "$diagnostic_spool_bytes"); fi
  if [[ -n $read_slots ]]; then args+=(--read-slots "$read_slots"); fi
  if $startup_interrupt; then args+=(--startup-interrupt); fi
  if $peer_refresh; then args+=(--peer-refresh); fi
  exec "$HOME/.flow-local/heavy.sh" "$0" "${args[@]}"
fi

legacy=068f7577a653e5c05299b124381d96917e5fa56f
revision=$(git rev-parse --verify "$revision^{commit}")
short=${revision:0:12}
scratch=$(mktemp -d /tmp/codex-real-browser-acceptance.XXXXXX)
run_id=${scratch##*.}
prefix="flow-codex-real-browser-acceptance-$(printf '%s' "$run_id" | tr '[:upper:]' '[:lower:]')"
evidence=${ACCEPTANCE_OUTPUT:-"$scratch/evidence"}
mkdir -m 700 -p "$evidence"
logs="$scratch/private"
mkdir -m 700 "$logs"
status_file="$evidence/commands.tsv"
gateway_pid=
client_pid=
db=
api=
network=
result=0
db_lock=
printf '%s\n' "$evidence"
printf 'revision\t%s\nlegacy\t%s\nprofile\t%s\n' "$revision" "$legacy" "$profile" > "$evidence/run.tsv"
printf 'journey\t%s\n' "$journey" >> "$evidence/run.tsv"
printf 'database memory\t%s\n' "$db_memory" >> "$evidence/run.tsv"
printf 'bootstrap read slots\t%s\n' "${read_slots:-default}" >> "$evidence/run.tsv"
if [[ -n $diagnostic_api ]]; then
  printf 'diagnostic API SHA-256\t%s\n' "$(shasum -a 256 "$diagnostic_api" | awk '{print $1}')" >> "$evidence/run.tsv"
fi
if [[ -n $diagnostic_spool_bytes ]]; then
  printf 'diagnostic spool bytes\t%s\n' "$diagnostic_spool_bytes" >> "$evidence/run.tsv"
fi

logged() {
  local label=$1 code=0
  shift
  "$@" || code=$?
  printf '%s\t%s\n' "$label" "$code" >> "$status_file"
  printf '%s exited %s\n' "$label" "$code" >&2
  return "$code"
}

stop_process() {
  local label=$1 target=$2 code=0
  [[ -n $target ]] || return 0
  if kill -0 "$target" 2>/dev/null; then logged "stop $label" kill -TERM "$target" || true; fi
  wait "$target" || code=$?
  printf 'wait %s\t%s\n' "$label" "$code" >> "$status_file"
}

stop_api() {
  if [[ -n $api ]]; then
    logged "remove $api" docker rm -f -v "$api" >/dev/null || result=1
    api=
  fi
}

stop_db() {
  local file
  for file in "$logs"/*.cid; do
    [[ -s $file ]] || continue
    logged "remove ${file##*/}" docker rm -f -v "$(cat "$file")" >/dev/null || result=1
    rm -f "$file"
  done
  if [[ -n $db ]]; then
    logged "remove $db" docker rm -f -v "$db" >/dev/null || result=1
    db=
  fi
  if [[ -n $network ]]; then
    logged "remove $network" docker network rm "$network" >/dev/null || result=1
    network=
  fi
}

cleanup() {
  local code=$?
  trap - EXIT INT TERM
  stop_process client "$client_pid"
  stop_api
  stop_process gateway "$gateway_pid"
  stop_db
  if [[ -n $db_lock ]]; then rmdir "$db_lock" || result=1; fi
  # Keep evidence even when the run fails before Chromium starts.
  if [[ $code != 0 || $result != 0 ]]; then
    printf 'Scratch acceptance evidence: %s\n' "$evidence" >&2
  fi
  rm -rf "$logs" "$scratch/legacy" "$scratch/acceptance" "$scratch/budget-api"
  if [[ $evidence != "$scratch/evidence" ]]; then rmdir "$scratch"; fi
  if [[ $code == 0 ]]; then code=$result; fi
  exit "$code"
}
trap cleanup EXIT
trap 'exit 143' INT TERM

ready() {
  local seconds=$1
  shift
  local until=$((SECONDS + seconds))
  until "$@" >/dev/null 2>&1; do
    if (( SECONDS >= until )); then return 1; fi
    sleep 1
  done
}

db_wait=0
if [[ $profile == budget || $journey == directory-budget ]]; then db_wait=120; fi
if ! logged 'reserve local acceptance database' ready "$db_wait" mkdir -m 700 /tmp/codex-real-browser-acceptance.lock; then
  printf '%s\n' 'Another acceptance run owns the local database slot.' >&2
  exit 1
fi
db_lock=/tmp/codex-real-browser-acceptance.lock

host_budget() {
  [[ $(uname -s) == Darwin ]] || return 0
  local load free
  load=$(sysctl -n vm.loadavg | awk '{print $2}') || return
  free=$(memory_pressure -Q | awk '/free percentage/ {print $(NF)+0}') || return
  if ! awk -v load="$load" -v free="$free" 'BEGIN {exit load >= 20 || free < 25}'; then
    printf 'Host guard stopped the run (free %s%%, load %s).\n' "$free" "$load" >&2
    return 1
  fi
}
logged 'check host budget' host_budget

image_tag() {
  printf 'flow-codex-real-browser-acceptance:%s-%s%s' "$short" "$1" "${image_suffix:-}"
}

if [[ $profile == budget || $journey == directory-budget ]]; then image_suffix=-budget; fi
build_image() {
  local selected=$1 tag
  tag=$(image_tag "$selected")
  local build_args=()
  if $reuse_images && logged "inspect $selected image" docker image inspect "$tag" >/dev/null 2>&1; then return; fi
  if [[ ${image_suffix:-} == -budget ]]; then
    local context="$scratch/budget-api" arch
    mkdir -p "$context" || return
    if [[ $journey == directory-budget && -n $diagnostic_api ]]; then
      cp "$diagnostic_api" "$context/flow-api" || return
    else
      git archive "$revision" api | tar -x -C "$context" --exclude 'api/server' --exclude 'api/data' || return
      arch=$(docker version --format '{{.Server.Arch}}') || return
      logged 'compile budget API' env CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOMAXPROCS=2 \
        go -C "$context/api" build -p 1 -trimpath -ldflags='-s -w' -o "$context/flow-api" ./cmd/server || return
    fi
    docker build --progress=plain -t "$tag" -f "$repo/scripts/acceptance/Dockerfile.budget" "$context"
    return
  fi
  if [[ $selected == true ]]; then build_args=(--build-arg VITE_PAGED_ISSUES=true); fi
  git archive "$revision" | docker build --progress=plain -t "$tag" ${build_args[@]+"${build_args[@]}"} -
}

images=()
for arm in "${arms[@]}"; do
  tag=$(image_tag "$arm")
  if [[ -n $diagnostic_image ]]; then
    tag=$diagnostic_image
  elif ! logged "build $arm image" build_image "$arm" > "$logs/build-$arm.log" 2>&1; then
    tail -n 24 "$logs/build-$arm.log" > "$evidence/build-$arm.failure.txt"
    exit 1
  fi
  image=$(logged "record $arm image ID" docker image inspect -f '{{.Id}}' "$tag")
  images+=("$image")
  printf 'image %s\t%s\n' "$arm" "$image" >> "$evidence/run.tsv"
done

if [[ $profile != budget && $journey != directory-budget && $journey != startup ]]; then
  pw="$repo/web/node_modules/.bin/playwright"
  if [[ ! -x $pw ]]; then
    (cd web && logged 'install browser dependencies' npm ci --no-audit --no-fund)
  fi
  logged 'install bundled Chromium' env PLAYWRIGHT_SKIP_BROWSER_GC=1 "$pw" install chromium
fi

mkdir -p "$scratch/legacy"
unpack_legacy() { git archive "$legacy" api | tar -x -C "$scratch/legacy"; }
logged 'extract pinned legacy API' unpack_legacy
cp "$repo/scripts/acceptance/legacy_rows.go" "$scratch/legacy/api/internal/store/acceptance_rows.go"
cp "$repo/scripts/acceptance/legacy_seed_test.go" "$repo/scripts/acceptance/gateway_test.go" "$scratch/legacy/api/cmd/server/"
(cd "$scratch/legacy/api" && logged 'compile legacy generator and gateway' env GOMAXPROCS=2 go test -p 1 -tags loadtest -c -o "$scratch/acceptance" ./cmd/server)

ready_api() {
  local base=$1 until=$((SECONDS + 600)) next_check=$SECONDS
  until curl -fsS --max-time 2 "$base/api/health" >/dev/null 2>&1; do
    [[ $(docker inspect -f '{{.State.Running}}' "$api") == true ]] || return 1
    if [[ $journey == directory-budget ]] && (( SECONDS >= next_check )); then
      host_budget || return
      next_check=$((SECONDS + 5))
    fi
    if (( SECONDS >= until )); then return 1; fi
    sleep 1
  done
}

wait_startup() {
  local base=$1 stop_mode=$2 until=$((SECONDS + 600)) live=false sampled=false status
  while (( SECONDS < until )); do
    if ! $live; then
      status=$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "$base/api/live") || true
      if [[ $status == 200 ]]; then live=true; fi
    fi
    status=$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "$base/api/health") || true
    if [[ $status == 200 ]]; then
      ! $stop_mode && $live
      return
    fi
    if [[ $status == 503 ]] && ! $sampled; then
      curl -s -o /dev/null --max-time 2 "$base/api/account/bootstrap" || true
      sampled=true
    fi
    if $stop_mode && [[ $status == 503 ]] && repair_checkpoint; then return; fi
    [[ $(docker inspect -f '{{.State.Running}}' "$api") == true ]] || return 1
    if $stop_mode && [[ $status == 503 ]]; then sleep 0.2; else sleep 1; fi
  done
  return 1
}

repair_checkpoint() {
  local query="SELECT COUNT(*) FROM record_journal_coverage WHERE last_field <> '' OR last_key <> ''"
  local rows
  rows=$(repair_checkpoint_count "$query OR seed_cursor IS NOT NULL") ||
    rows=$(repair_checkpoint_count "$query") || return 1
  [[ $rows =~ ^[1-9][0-9]*$ ]]
}

repair_checkpoint_count() {
  # The password is read inside the disposable DB container.
  if [[ $dialect == mysql ]]; then
    docker exec "$db" sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql --protocol=tcp -h127.0.0.1 -u flow -NB flow -e "$1"' sh "$1" 2>/dev/null
  else
    docker exec "$db" sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" exec psql -h127.0.0.1 -U flow -d flow -Atc "$1"' sh "$1" 2>/dev/null
  fi
}

startup_evidence() {
  local gateway_dir=$1 run=$2 attempt=$3 started=$4 out="$2/$3"
  mkdir -m 700 "$out" || return
  logged "collect $attempt startup log" docker logs --since "$started" "$api" > "$gateway_dir/server.log" 2>&1 || return
  logged "collect $attempt startup evidence" node "$repo/scripts/acceptance/evidence.mjs" readiness "$gateway_dir" "$out" "$started"
}

startup_bootstrap() {
  ACCEPTANCE_URL="$1" ACCEPTANCE_SEED_DIR="$logs/$dialect" node --input-type=module -e '
    import { readFile } from "node:fs/promises"
    import { join } from "node:path"
    import { api, drain } from "./scripts/acceptance/load.mjs"
    const seed = async file => JSON.parse(await readFile(join(process.env.ACCEPTANCE_SEED_DIR, file), "utf8"))
    const { workspace } = await seed("seed.json")
    const [session] = await seed("sessions.json")
    const response = await api(session, workspace, "startup-bootstrap")("GET", "/api/issue-records/bootstrap")
    await drain(response)
    if (response.status !== 200) process.exitCode = 1
  '
}

measure_startup() {
  local base=$1 gateway_dir=$2 run=$3 started=$4 addr exit_code attempt=initial
  if $startup_interrupt; then
    if ! logged 'wait for committed repair checkpoint' wait_startup "$base" true; then
      startup_evidence "$gateway_dir" "$run" interrupted "$started"
      return 1
    fi
    logged 'kill API during journal repair' docker kill --signal KILL "$api" >/dev/null || return
    exit_code=$(logged 'read interrupted API exit' docker inspect -f '{{.State.ExitCode}}' "$api") || return
    printf 'API interrupted stop\t%s\n' "$exit_code" >> "$status_file"
    [[ $exit_code == 137 ]] || return 1
    logged 'verify durable repair checkpoint survives kill' repair_checkpoint || return
    startup_evidence "$gateway_dir" "$run" interrupted "$started" || return
    logged 'restart interrupted API' docker start "$api" >/dev/null || return
    addr=$(logged 'find interrupted restart port' docker port "$api" 8080/tcp) || return
    printf 'http://%s\n' "$addr" > "$gateway_dir/upstream" || return
    started=$(logged 'read interrupted restart time' docker inspect -f '{{.State.StartedAt}}' "$api") || return
    attempt=resumed
  fi
  if ! logged "wait for $attempt readiness" wait_startup "$base" false; then
    startup_evidence "$gateway_dir" "$run" "$attempt" "$started"
    return 1
  fi
  logged "verify $attempt bootstrap after readiness" startup_bootstrap "$base" || result=1
  sleep 6 # Allow telemetry to export the completed startup phases.
  startup_evidence "$gateway_dir" "$run" "$attempt" "$started" || return
  logged 'clean stop of ready API' docker stop -t 25 "$api" >/dev/null || return
  exit_code=$(logged 'read clean stop exit' docker inspect -f '{{.State.ExitCode}}' "$api") || return
  printf 'API clean stop\t%s\n' "$exit_code" >> "$status_file"
  [[ $exit_code == 0 ]] || return 1
  logged 'restart clean API' docker start "$api" >/dev/null || return
  addr=$(logged 'find clean restart port' docker port "$api" 8080/tcp) || return
  printf 'http://%s\n' "$addr" > "$gateway_dir/upstream" || return
  started=$(logged 'read clean restart time' docker inspect -f '{{.State.StartedAt}}' "$api") || return
  if ! logged 'wait for clean restart readiness' wait_startup "$base" false; then
    startup_evidence "$gateway_dir" "$run" clean "$started"
    return 1
  fi
  logged 'verify clean restart bootstrap after readiness' startup_bootstrap "$base" || result=1
  sleep 6
  startup_evidence "$gateway_dir" "$run" clean "$started"
}

run_arm() {
  local dialect=$1 arm=$2 container_dsn=$3 image=$4 label="$1-$2"
  local mounts=()
  if [[ -n $diagnostic_api ]]; then
    label="$label-diagnostic"
    mounts=(--mount "type=bind,src=$diagnostic_api,dst=/app/flow-api,readonly")
  fi
  local run="$evidence/$label"
  local port telemetry_port otlp_bind otlp_prefix base
  local gateway_dir="$logs/$label" code=0
  local db_args=()
  local client=browser summary_mode=summarize
  if [[ $journey == directory-budget ]]; then
    client=directories
    summary_mode=directories
  elif [[ $profile == budget ]]; then
    client=bootstrap-load
    summary_mode=summarize-budget
  fi
  mkdir -m 700 "$run" "$gateway_dir" || return
  otlp_prefix=$(openssl rand -hex 16) || return
  otlp_bind=0.0.0.0
  if [[ $(uname -s) == Linux ]]; then
    otlp_bind=$(docker network inspect bridge -f '{{(index .IPAM.Config 0).Gateway}}') || return
    db_args=(--add-host host.docker.internal:host-gateway)
  fi
  if [[ $journey == document-save ]]; then db_args+=(-e FLOW_SLOW_MUTATION_MS=1); fi
  if [[ -n $read_slots ]]; then db_args+=(-e "FLOW_METADATA_READ_CONCURRENCY=$read_slots"); fi
  env ACCEPTANCE_GATEWAY_DIR="$gateway_dir" ACCEPTANCE_OTLP_PREFIX="$otlp_prefix" ACCEPTANCE_OTLP_BIND="$otlp_bind" ACCEPTANCE_JOURNEY="$fixture" \
    "$scratch/acceptance" -test.run '^TestAcceptanceGateway$' -test.timeout 0 > "$gateway_dir/gateway.log" 2>&1 &
  gateway_pid=$!
  if ! logged 'wait for gateway listeners' ready 15 test -s "$gateway_dir/ports.json"; then
    tail -n 12 "$gateway_dir/gateway.log" > "$run/startup.failure.txt"
    return 1
  fi
  read -r port telemetry_port < <(node -e 'console.log(require(process.argv[1]).join(" "))' "$gateway_dir/ports.json") || return
  base="http://127.0.0.1:$port"
  cat > "$gateway_dir/server.yaml" <<EOF || return
version: 1
server:
  log:
    format: json
  telemetry:
    enabled: true
    allowHttp: true
    endpoint: http://host.docker.internal:${telemetry_port}/${otlp_prefix}
    sampleRate: 1
    interval: 5s
    slowRequest: 1s
EOF
  if [[ -n $diagnostic_spool_bytes ]]; then
    printf '  database:\n    metadataSpoolBytes: %s\n' "$diagnostic_spool_bytes" >> "$gateway_dir/server.yaml" || return
  fi
  chmod 644 "$gateway_dir/server.yaml" || return
  api="$prefix-$dialect-api"
  FLOW_DATABASE_DRIVER=$dialect FLOW_DATABASE_URL=$container_dsn FLOW_APP_URL=$base \
    logged "start $label API" docker run -d --pull=never --name "$api" --network "$network" --memory 1800m \
      --log-opt max-size=40m --log-opt max-file=2 -p 127.0.0.1::8080 ${db_args[@]+"${db_args[@]}"} \
      --read-only --cap-drop ALL --security-opt no-new-privileges --volume /app/data -e TMPDIR=/app/data \
      -e FLOW_DATABASE_DRIVER -e FLOW_DATABASE_URL -e FLOW_APP_URL \
      --mount "type=bind,src=$gateway_dir/server.yaml,dst=/etc/flow/config.yaml,readonly" \
      ${mounts[@]+"${mounts[@]}"} "$image" /app/flow-api --config /etc/flow/config.yaml >/dev/null || return
  local api_addr
  if [[ $journey == startup ]]; then
    api_addr=$(logged "find $label API port" docker port "$api" 8080/tcp) || return
    printf 'http://%s\n' "$api_addr" > "$gateway_dir/upstream" || return
    local started
    started=$(logged 'read API start time' docker inspect -f '{{.State.StartedAt}}' "$api") || return
    measure_startup "$base" "$gateway_dir" "$run" "$started"
    return
  fi
  if ! api_addr=$(logged "find $label API port" docker port "$api" 8080/tcp) || [[ -z $api_addr ]] ||
    ! printf 'http://%s\n' "$api_addr" > "$gateway_dir/upstream" ||
    ! logged "wait for $label upgrade and health" ready_api "$base"; then
    logged "collect $label startup log" docker logs "$api" > "$gateway_dir/server.log" 2>&1 || true
    logged "collect $label container state" docker inspect -f '{{json .State}}' "$api" > "$gateway_dir/state.json" || true
    logged "summarize $label startup" node "$repo/scripts/acceptance/evidence.mjs" startup "$gateway_dir" "$run" || true
    return 1
  fi
  logged "collect $label startup log" docker logs "$api" > "$gateway_dir/server.log" 2>&1 || return
  bounded_admitted() {
    grep -q '"msg":"bounded metadata memory"' "$gateway_dir/server.log" &&
      ! grep -Eq 'bounded workspace admission failed|bounded metadata.*using legacy' "$gateway_dir/server.log"
  }
  if ! logged 'verify bounded mode was admitted' bounded_admitted; then
    logged "collect $label container state" docker inspect -f '{{json .State}}' "$api" > "$gateway_dir/state.json" || true
    logged "summarize $label startup" node "$repo/scripts/acceptance/evidence.mjs" startup "$gateway_dir" "$run" || true
    return 1
  fi
  if [[ $journey == directory-budget ]]; then
    logged "collect $label container state" docker inspect -f '{{json .State}}' "$api" > "$gateway_dir/state.json" || return
  fi
  env ACCEPTANCE_URL="$base" ACCEPTANCE_DB="$db" ACCEPTANCE_API="$api" ACCEPTANCE_GATEWAY_PID="$gateway_pid" \
    ACCEPTANCE_PROFILE="$profile" ACCEPTANCE_JOURNEY="$journey" ACCEPTANCE_SEED_DIR="$logs/$dialect" ACCEPTANCE_ARTIFACTS="$run" \
    node "$repo/scripts/acceptance/$client.mjs" &
  client_pid=$!
  wait "$client_pid" || code=$?
  client_pid=
  printf '%s %s\t%s\n' "$client" "$label" "$code" >> "$status_file"
  printf '%s %s exited %s\n' "$client" "$label" "$code" >&2
  if [[ $code != 0 ]]; then result=1; fi
  # Give the exporter one batch interval to drain browser and load requests.
  sleep 6
  logged "collect $label server log" docker logs "$api" > "$gateway_dir/server.log" 2>&1 || return
  logged "summarize $label evidence" node "$repo/scripts/acceptance/evidence.mjs" "$summary_mode" "$gateway_dir" "$run" || result=1
  if $peer_refresh; then
    stop_api
    logged 'browser during peer installation' timeout -k 5s 225s env \
      ACCEPTANCE_URL="$base" ACCEPTANCE_GATEWAY_DIR="$gateway_dir" ACCEPTANCE_SEED_DIR="$logs/$dialect" ACCEPTANCE_ARTIFACTS="$run" \
      FLOW_DATABASE_URL="$container_dsn" node "$repo/scripts/acceptance/refresh.mjs" \
      "$image" "$network" "$db" "$addr" "$otlp_bind" "$logs" || result=1
  fi
  return 0
}

for dialect in "${dialects[@]}"; do
  network="$prefix-$dialect-net"
  logged "create $network" docker network create "$network" >/dev/null
  db="$prefix-$dialect"
  password=$(openssl rand -hex 16)
  if [[ $dialect == mysql ]]; then
    port=3306
    MYSQL_DATABASE=flow MYSQL_USER=flow MYSQL_PASSWORD=$password MYSQL_ROOT_PASSWORD=$(openssl rand -hex 16) \
      logged "start MySQL ($db_memory)" docker run -d --name "$db" --network "$network" --memory "$db_memory" -p "127.0.0.1::$port" \
        -e MYSQL_DATABASE -e MYSQL_USER -e MYSQL_PASSWORD -e MYSQL_ROOT_PASSWORD mysql:8.4 --log-bin-trust-function-creators=1 >/dev/null
    logged 'wait for MySQL' ready 240 docker exec "$db" mysqladmin --protocol=tcp --host=127.0.0.1 ping
    suffix=
  else
    port=5432
    POSTGRES_DB=flow POSTGRES_USER=flow POSTGRES_PASSWORD=$password \
      logged "start PostgreSQL ($db_memory)" docker run -d --name "$db" --network "$network" --memory "$db_memory" -p "127.0.0.1::$port" \
        -e POSTGRES_DB -e POSTGRES_USER -e POSTGRES_PASSWORD postgres:17-alpine >/dev/null
    logged 'wait for PostgreSQL' ready 240 docker exec "$db" pg_isready -h 127.0.0.1 -U flow -d flow
    suffix='?sslmode=disable'
  fi
  addr=$(logged "find $dialect DB port" docker port "$db" "$port/tcp")
  host_dsn="$dialect://flow:$password@$addr/flow$suffix"
  container_dsn="$dialect://flow:$password@$db:$port/flow$suffix"
  mkdir -m 700 "$logs/$dialect"
  if ! logged "generate $dialect legacy rows" env FLOW_DATABASE_DRIVER="$dialect" FLOW_DATABASE_URL="$host_dsn" \
    ACCEPTANCE_SEED_DIR="$logs/$dialect" ACCEPTANCE_PROFILE="$profile" ACCEPTANCE_JOURNEY="$fixture" GOMAXPROCS=2 GOMEMLIMIT=850MiB \
    "$scratch/acceptance" -test.run '^TestAcceptanceSeed$' -test.timeout 40m -test.v > "$logs/$dialect/seed.log" 2>&1; then
    node "$repo/scripts/acceptance/evidence.mjs" seed "$logs/$dialect" "$evidence" "$dialect" || true
    exit 1
  fi
  cp "$logs/$dialect/seed.json" "$evidence/seed-$dialect.json"
  for arm_index in "${!arms[@]}"; do
    if ! run_arm "$dialect" "${arms[$arm_index]}" "$container_dsn" "${images[$arm_index]}"; then result=1; fi
    stop_api
    stop_process gateway "$gateway_pid"
    gateway_pid=
  done
  stop_db
done
exit "$result"
