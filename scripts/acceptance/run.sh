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
    --help)
      printf '%s\n' 'run.sh [--profile full|ci|authorization|budget] [--db mysql|postgres] [--paged default|true]' \
        '       [--journey all|document-save|directory-budget]' \
        '       [--revision origin/main] [--reuse-images] [--diagnostic-api /tmp/flow-api]' \
        '       [--diagnostic-image local-image] [--diagnostic-spool-bytes bytes] [--read-slots slots]'
      exit 0 ;;
    *) printf 'Unknown option %s\n' "$1" >&2; exit 2 ;;
  esac
  shift
done
[[ $profile == full || $profile == ci || $profile == authorization || $profile == budget ]] || exit 2
[[ $journey == all || $journey == document-save || $journey == directory-budget ]] || exit 2
[[ ( $profile != authorization && $profile != budget ) || $journey != document-save ]] || exit 2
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
  args=(--profile "$profile" --journey "$journey" --revision "$revision")
  if [[ ${#dialects[@]} == 1 ]]; then args+=(--db "${dialects[0]}"); fi
  if [[ ${#arms[@]} == 1 ]]; then args+=(--paged "${arms[0]}"); fi
  if $reuse_images; then args+=(--reuse-images); fi
  if [[ -n $diagnostic_api ]]; then args+=(--diagnostic-api "$diagnostic_api"); fi
  if [[ -n $diagnostic_image ]]; then args+=(--diagnostic-image "$diagnostic_image"); fi
  if [[ -n $diagnostic_spool_bytes ]]; then args+=(--diagnostic-spool-bytes "$diagnostic_spool_bytes"); fi
  if [[ -n $read_slots ]]; then args+=(--read-slots "$read_slots"); fi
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

for arm in "${arms[@]}"; do
  if [[ -n $diagnostic_image ]]; then
    logged "record $arm diagnostic image ID" docker image inspect -f '{{.Id}}' "$diagnostic_image" >> "$evidence/run.tsv"
  elif logged "build $arm image" build_image "$arm" > "$logs/build-$arm.log" 2>&1; then
    logged "record $arm image ID" docker image inspect -f '{{.Id}}' "$(image_tag "$arm")" >> "$evidence/run.tsv"
  else
    tail -n 24 "$logs/build-$arm.log" > "$evidence/build-$arm.failure.txt"
    exit 1
  fi
done

if [[ $profile != budget && $journey != directory-budget ]]; then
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

run_arm() {
  local dialect=$1 arm=$2 container_dsn=$3 label="$1-$2"
  local mounts=()
  if [[ -n $diagnostic_api ]]; then
    label="$label-diagnostic"
    mounts=(--mount "type=bind,src=$diagnostic_api,dst=/app/flow-api,readonly")
  fi
  local run="$evidence/$label"
  local port telemetry_port otlp_bind otlp_prefix base tag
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
  if [[ -n $diagnostic_spool_bytes ]]; then db_args+=(-e "FLOW_METADATA_SOURCE_DISK_BYTES=$diagnostic_spool_bytes"); fi
  if [[ $journey == document-save ]]; then db_args+=(-e FLOW_SLOW_MUTATION_MS=1); fi
  if [[ -n $read_slots ]]; then db_args+=(-e "FLOW_METADATA_READ_CONCURRENCY=$read_slots"); fi
  env ACCEPTANCE_GATEWAY_DIR="$gateway_dir" ACCEPTANCE_OTLP_PREFIX="$otlp_prefix" ACCEPTANCE_OTLP_BIND="$otlp_bind" \
    "$scratch/acceptance" -test.run '^TestAcceptanceGateway$' -test.timeout 0 > "$gateway_dir/gateway.log" 2>&1 &
  gateway_pid=$!
  if ! logged 'wait for gateway listeners' ready 15 test -s "$gateway_dir/ports.json"; then
    tail -n 12 "$gateway_dir/gateway.log" > "$run/startup.failure.txt"
    return 1
  fi
  read -r port telemetry_port < <(node -e 'console.log(require(process.argv[1]).join(" "))' "$gateway_dir/ports.json") || return
  base="http://127.0.0.1:$port"
  tag=${diagnostic_image:-$(image_tag "$arm")}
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
  chmod 644 "$gateway_dir/server.yaml" || return
  api="$prefix-$dialect-api"
  FLOW_DATABASE_DRIVER=$dialect FLOW_DATABASE_URL=$container_dsn FLOW_APP_URL=$base FLOW_BOUNDED_METADATA=on \
    logged "start $label API" docker run -d --name "$api" --network "$network" --memory 1800m \
      --log-opt max-size=40m --log-opt max-file=2 -p 127.0.0.1::8080 ${db_args[@]+"${db_args[@]}"} \
      --read-only --cap-drop ALL --security-opt no-new-privileges --volume /app/data -e TMPDIR=/app/data \
      -e FLOW_DATABASE_DRIVER -e FLOW_DATABASE_URL -e FLOW_APP_URL -e FLOW_BOUNDED_METADATA \
      --mount "type=bind,src=$gateway_dir/server.yaml,dst=/etc/flow/config.yaml,readonly" \
      ${mounts[@]+"${mounts[@]}"} "$tag" /app/flow-api --config /etc/flow/config.yaml >/dev/null || return
  local api_addr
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
    rg -q '"msg":"bounded metadata memory"' "$gateway_dir/server.log" &&
      ! rg -q 'bounded workspace admission failed|bounded metadata.*using legacy' "$gateway_dir/server.log"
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
      logged 'start MySQL (2 GiB)' docker run -d --name "$db" --network "$network" --memory 2g -p "127.0.0.1::$port" \
        -e MYSQL_DATABASE -e MYSQL_USER -e MYSQL_PASSWORD -e MYSQL_ROOT_PASSWORD mysql:8.4 --log-bin-trust-function-creators=1 >/dev/null
    logged 'wait for MySQL' ready 240 docker exec "$db" mysqladmin --protocol=tcp --host=127.0.0.1 ping
    suffix=
  else
    port=5432
    POSTGRES_DB=flow POSTGRES_USER=flow POSTGRES_PASSWORD=$password \
      logged 'start PostgreSQL (2 GiB)' docker run -d --name "$db" --network "$network" --memory 2g -p "127.0.0.1::$port" \
        -e POSTGRES_DB -e POSTGRES_USER -e POSTGRES_PASSWORD postgres:17-alpine >/dev/null
    logged 'wait for PostgreSQL' ready 240 docker exec "$db" pg_isready -h 127.0.0.1 -U flow -d flow
    suffix='?sslmode=disable'
  fi
  addr=$(logged "find $dialect DB port" docker port "$db" "$port/tcp")
  host_dsn="$dialect://flow:$password@$addr/flow$suffix"
  container_dsn="$dialect://flow:$password@$db:$port/flow$suffix"
  mkdir -m 700 "$logs/$dialect"
  if ! logged "generate $dialect legacy rows" env FLOW_DATABASE_DRIVER="$dialect" FLOW_DATABASE_URL="$host_dsn" \
    ACCEPTANCE_SEED_DIR="$logs/$dialect" ACCEPTANCE_PROFILE="$profile" GOMAXPROCS=2 GOMEMLIMIT=850MiB \
    "$scratch/acceptance" -test.run '^TestAcceptanceSeed$' -test.timeout 40m -test.v > "$logs/$dialect/seed.log" 2>&1; then
    node "$repo/scripts/acceptance/evidence.mjs" seed "$logs/$dialect" "$evidence" "$dialect" || true
    exit 1
  fi
  cp "$logs/$dialect/seed.json" "$evidence/seed-$dialect.json"
  for arm in "${arms[@]}"; do
    if ! run_arm "$dialect" "$arm" "$container_dsn"; then result=1; fi
    stop_api
    stop_process gateway "$gateway_pid"
    gateway_pid=
  done
  stop_db
done
exit "$result"
