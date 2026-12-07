#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
umask 077
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

# Reuse the historical non-test path and line to catch a path-wide exception.
file=api/internal/store/scale_p21_legacy_content_image.go
line=275
source="$scratch/source"
mkdir -p "$source/$(dirname -- "$file")"
git -C "$source" init --quiet

# Generate the value at runtime so the check itself contains no key literal.
fixture=$(printf '%s' 'Flow Gitleaks regression fixture' | sha256sum)
{
	printf 'package store\n\n'
	awk -v line="$line" 'BEGIN { for (i = 3; i < line; i++) print "" }'
	printf 'const providerAPIKey = "%s"\n' "${fixture%% *}"
} > "$source/$file"
git -C "$source" add -- "$file"

status=0
gitleaks git --pre-commit --staged --no-banner --redact=100 --exit-code=23 \
	--config "$root/.gitleaks.toml" --gitleaks-ignore-path "$root/.gitleaksignore" \
	--report-format=json --report-path="$scratch/report.json" "$source" \
	> "$scratch/scan.log" 2>&1 || status=$?
if [ "$status" -ne 23 ]; then
	printf 'Expected Gitleaks to report the synthetic key with exit 23, got %s\n' "$status" >&2
	exit 1
fi

if ! jq -e --arg file "$file" --argjson line "$line" \
	'any(.[]; .RuleID == "generic-api-key" and .File == $file and .StartLine == $line)' \
	"$scratch/report.json" > /dev/null; then
	printf 'Expected generic-api-key in %s at line %s\n' "$file" "$line" >&2
	exit 1
fi
printf '%s\n' 'Gitleaks detected the synthetic API key in the non-test file.'
