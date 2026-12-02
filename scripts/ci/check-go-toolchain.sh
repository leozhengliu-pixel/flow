#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
go_mod="$root/api/go.mod"

toolchain=$(sed -nE 's/^toolchain[[:space:]]+go([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p' "$go_mod" | head -n 1)
if [ -z "$toolchain" ]; then
	toolchain=$(sed -nE 's/^go[[:space:]]+([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p' "$go_mod" | head -n 1)
fi
if [ -z "$toolchain" ]; then
	echo "api/go.mod has no go or toolchain version" >&2
	exit 1
fi

status=0
for dockerfile in "$root/Dockerfile" "$root/deploy/egress-proxy/Dockerfile"; do
	versions=$(sed -nE 's/.*golang:([0-9]+\.[0-9]+(\.[0-9]+)?)-alpine.*/\1/p' "$dockerfile")
	if [ -z "$versions" ]; then
		echo "$dockerfile has no pinned golang alpine image" >&2
		status=1
		continue
	fi
	for version in $versions; do
		if [ "$version" != "$toolchain" ]; then
			echo "$dockerfile uses Go $version, api/go.mod requires Go $toolchain" >&2
			status=1
		fi
	done
done

if [ "$status" -ne 0 ]; then
	exit "$status"
fi

echo "Docker Go toolchains match api/go.mod Go $toolchain"
