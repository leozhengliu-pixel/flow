#!/bin/sh
set -eu

if [ "$#" -ne 5 ]; then
	echo "usage: container-smoke.sh IMAGE DRIVER DATABASE_URL PORT CONTAINER_NAME" >&2
	exit 2
fi

image=$1
driver=$2
database_url=$3
port=$4
container=$5

scratch=$(mktemp -d "${TMPDIR:-/tmp}/flow-container-smoke.XXXXXX")
cleanup() {
	docker rm -f -v "$container" >/dev/null 2>&1 || true
	rm -rf "$scratch"
}
trap cleanup EXIT INT TERM

docker rm -f -v "$container" >/dev/null 2>&1 || true
started=$(date +%s)
docker run -d --name "$container" --memory 2g \
	--add-host host.docker.internal:host-gateway \
	-p "127.0.0.1:${port}:8080" \
	-e FLOW_DATABASE_DRIVER="$driver" \
	-e FLOW_DATABASE_URL="$database_url" \
	-e FLOW_DEV_AUTH_TOKENS=true \
	-e FLOW_APP_URL="http://127.0.0.1:${port}" \
	-e FLOW_REDIS_MODE=disabled \
	"$image" >/dev/null

health=000
for _ in $(seq 1 90); do
	health=$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:${port}/api/health" 2>/dev/null || true)
	if [ "$health" = 200 ]; then
		break
	fi
	running=$(docker inspect -f '{{.State.Running}}' "$container" 2>/dev/null || true)
	if [ "$running" != true ]; then
		exit_code=$(docker inspect -f '{{.State.ExitCode}}' "$container" 2>/dev/null || echo unknown)
		echo "$driver container exited before health check, exit code $exit_code" >&2
		docker logs "$container" >&2 || true
		exit 1
	fi
	sleep 1
done
if [ "$health" != 200 ]; then
	echo "$driver health check returned HTTP $health" >&2
	docker logs "$container" >&2 || true
	exit 1
fi

email="flow-smoke-${driver}-$(date +%s)-$$@example.test"
password='flow-smoke-password'
register_status=$(curl -sS -o "$scratch/register.json" -w '%{http_code}' \
	-H 'Content-Type: application/json' \
	--data "{\"name\":\"Flow Smoke\",\"email\":\"$email\",\"password\":\"$password\"}" \
	"http://127.0.0.1:${port}/api/auth/register")
if [ "$register_status" != 201 ]; then
	echo "$driver registration returned HTTP $register_status" >&2
	exit 1
fi

verification_token=$(jq -r '.verificationToken // empty' "$scratch/register.json")
if [ -z "$verification_token" ]; then
	echo "$driver registration did not return a verification token" >&2
	exit 1
fi
verify_status=$(curl -sS -o /dev/null -w '%{http_code}' \
	-H 'Content-Type: application/json' \
	--data "{\"token\":\"$verification_token\"}" \
	"http://127.0.0.1:${port}/api/auth/verify-email")
if [ "$verify_status" != 200 ]; then
	echo "$driver email verification returned HTTP $verify_status" >&2
	exit 1
fi

login_status=$(curl -sS -o "$scratch/login.json" -w '%{http_code}' \
	-H 'Content-Type: application/json' \
	--data "{\"email\":\"$email\",\"password\":\"$password\"}" \
	-c "$scratch/cookies" \
	"http://127.0.0.1:${port}/api/auth/login")
if [ "$login_status" != 200 ]; then
	echo "$driver sign-in returned HTTP $login_status" >&2
	exit 1
fi

finished=$(date +%s)
echo "$driver smoke passed: health=200 registration=201 sign-in=200 startup_seconds=$((finished - started))"
