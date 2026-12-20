#!/usr/bin/env bash
# Was this exact tree already tested by CI? (OPS-042)
#
# verify-merge.sh pushes the rebased pull request head, waits for its
# pull_request run to pass and then fast-forwards main to the same commit,
# so the main push used to run check, the four test shards and security a
# second time on the same files (~20 minutes) before publishing the image.
#
#   tested-tree.sh find TREE   prints tested=true run=<id> if a ci.yml run
#                              recorded TREE as tested, tested=false otherwise
#
# The record: the `test-integration` job of a ci.yml run uploads the artifact
# tested-tree-<git tree hash of the tested commit> only when check, security
# and every test shard of that run succeeded. For a pull request the tested
# commit is GitHub's merge commit (refs/pull/N/merge, what every job checks
# out), so its tree is exactly the files that were linted, scanned and
# tested, workflow and Makefile included. A main commit with the same tree
# has byte-identical files; same tree = same test inputs.
#
# Accepted only when the artifact is not expired and its run is a run of
# .github/workflows/ci.yml in this repository (no fork) whose latest
# attempt has check, security and test-integration successful. Anything
# else, an API error included, is tested=false: the full run.
set -uo pipefail
repo=${GITHUB_REPOSITORY:?}
workflow=.github/workflows/ci.yml

find_tree() {
	local tree=$1 ids id meta path head base jobs ok j
	[[ $tree =~ ^[0-9a-f]{40}([0-9a-f]{24})?$ ]] || { echo "not a tree hash: $tree" >&2; return 1; }
	ids=$(gh api -X GET "repos/$repo/actions/artifacts" -f name="tested-tree-$tree" -f per_page=100 \
		--jq '.artifacts[] | select(.expired | not) | .workflow_run.id') || return 1
	for id in $ids; do
		meta=$(gh api "repos/$repo/actions/runs/$id" --jq '[.path, .head_repository.full_name, .repository.full_name] | @tsv') || continue
		IFS=$'\t' read -r path head base <<<"$meta"
		if [ "$path" != "$workflow" ] || [ "$head" != "$repo" ] || [ "$base" != "$repo" ]; then
			echo "run $id: $path from $head into $base, not accepted" >&2
			continue
		fi
		jobs=$(gh api "repos/$repo/actions/runs/$id/jobs?filter=latest&per_page=100" --jq '.jobs[] | "\(.name)\t\(.conclusion)"') || continue
		ok=1
		for j in check security test-integration; do
			grep -qxF "$j"$'\t'success <<<"$jobs" || ok=0
		done
		if [ "$ok" = 1 ]; then
			echo "run=$id"
			return 0
		fi
		echo "run $id: check/security/test-integration not all successful" >&2
	done
	return 1
}

case "${1:-}" in
find)
	if out=$(find_tree "${2:-}"); then
		echo "tested=true"
		echo "$out"
	else
		echo "tested=false"
	fi
	;;
*)
	echo "usage: $0 find TREE" >&2
	exit 2
	;;
esac
