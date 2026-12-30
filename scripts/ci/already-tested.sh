#!/usr/bin/env bash
# Print pull_request=<number> when a commit on main holds exactly the files that
# its merged pull request already passed the CI workflow with.
#
#   already-tested.sh SHA
#
# Prints pull_request= (empty) in every other case, including when GitHub does
# not answer, so the complete checks run. Needs gh with GH_TOKEN and the
# repository name in GITHUB_REPOSITORY.
set -euo pipefail

sha=${1:?usage: already-tested.sh SHA}
api=repos/${GITHUB_REPOSITORY:?}

full() {
  echo "Running the complete checks: $1" >&2
  echo 'pull_request='
  exit 0
}

pull=$(gh api "$api/commits/$sha/pulls" --jq "map(select(.merge_commit_sha == \"$sha\"))[0] | select(.) | \"\(.number) \(.head.sha)\"") ||
  full 'the pull request could not be read'
read -r number head <<< "$pull" || true
[ -n "${head:-}" ] || full 'the commit does not come from a pull request'

tree=$(gh api "$api/git/commits/$sha" --jq .tree.sha) || full 'the files could not be compared'
tested=$(gh api "$api/git/commits/$head" --jq .tree.sha) || full 'the files could not be compared'
[ "$tree" = "$tested" ] || full "main differs from pull request $number"

passed=$(gh api "$api/actions/workflows/ci.yml/runs?head_sha=$head&event=pull_request&status=success" --jq .total_count) ||
  full 'the earlier run could not be read'
[ "$passed" -gt 0 ] || full "pull request $number has no successful run"

echo "pull request $number passed with the same files" >&2
echo "pull_request=$number"
