#!/usr/bin/env bash
# Splits `make test-integration` (go test -race -tags=integration ./...)
# over N CI jobs (OPS-042). One package, cmd/koro (the authz matrix and the
# commerce flows: most of the work), is split by top-level test; every
# other package runs whole in one shard.
#
#   test-shard.sh plan K N DIR   write shard K's plan to DIR (no build)
#   test-shard.sh run K N DIR    plan, then run shard K; DIR gets the plan,
#                                the go test -json streams and results.tsv
#   test-shard.sh verify N DIR   DIR/test-shard-1..N (the shards' DIRs): prove
#                                the shards together ran every package and
#                                every top-level test exactly once
#
# The plan is a pure function of the tree: `go list ./...` (the package set
# of `go test ./...`) and the `func TestXxx(*testing.T)` declarations of
# cmd/koro's test files (go list's file set for -tags=integration). Each
# list is dealt by weight (test-weights.tsv, OPS-050): heaviest first, to
# the shard with the least so far. The weights only move tests between
# shards. Shards 1..N-1 run their cmd/koro tests with
# -run '^(A|B|...)$'; shard N runs cmd/koro with -skip over every test the
# other shards run, so a test the declaration scan missed (an Example, a
# Fuzz seed, an odd signature) still runs, in shard N. The go test command
# and its flags come from the Makefile (make -n test-integration): the
# shards run what `make test-integration` runs, on a subset.
set -euo pipefail
heavy_dir=./cmd/koro
scripts=$(cd "$(dirname "$0")" && pwd)

die() {
	echo "::error::test-shard: $*" >&2
	exit 2
}

# alt NAME...: ^(A|B)$ (names are Go identifiers: no regexp metacharacters)
alt() {
	local IFS='|'
	printf '^(%s)$' "$*"
}

# deal N <NAMES: "SHARD<TAB>NAME" for every line of NAMES. A name without a
# weight counts as 3 s; ties go by name and to the lowest shard.
deal() {
	awk -v weights="$scripts/test-weights.tsv" '
		BEGIN {while ((getline line <weights) > 0) if (split(line, f, "\t") == 2 && f[1] + 0 > 0) w[f[2]] = f[1] + 0}
		{print ($0 in w ? w[$0] : 3) "\t" $0}' |
		LC_ALL=C sort -t $'\t' -k1,1nr -k2,2 |
		awk -F '\t' -v n="$1" '{
			to = 1
			for (s = 2; s <= n; s++) if (load[s] + 0 < load[to] + 0) to = s
			load[to] += $1
			print to "\t" $2
		}'
}

plan() {
	local k=$1 n=$2 dir=$3
	[[ $n =~ ^[1-9][0-9]*$ && $k =~ ^[1-9][0-9]*$ && $k -le $n ]] || die "want 1 <= K <= N (K=$k N=$n)"
	[ -r "$scripts/test-weights.tsv" ] || die "no test-weights.tsv"
	mkdir -p "$dir"
	# GOFLAGS may carry -json (CI): go list would print JSON.
	GOFLAGS= go list -tags=integration ./... | LC_ALL=C sort >"$dir/packages.txt"
	heavy=$(GOFLAGS= go list -tags=integration "$heavy_dir")
	grep -qxF "$heavy" "$dir/packages.txt" || die "$heavy is not in go list ./..."
	echo "$heavy" >"$dir/heavy.txt"
	# shellcheck disable=SC2016 # a go list template, not a shell expansion
	GOFLAGS= go list -tags=integration -f '{{$d := .Dir}}{{range .TestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}' "$heavy_dir" |
		grep . | while read -r f; do
		sed -nE 's/^func (Test[A-Za-z0-9_]*)\([A-Za-z_][A-Za-z0-9_]* \*testing\.T\).*/\1/p' "$f"
	done | LC_ALL=C sort -u >"$dir/heavy-tests.txt"
	[ -s "$dir/heavy-tests.txt" ] || die "no tests found in $heavy"

	{ grep -vxF "$heavy" "$dir/packages.txt" || true; } | deal "$n" >"$dir/deal-packages.txt"
	deal "$n" <"$dir/heavy-tests.txt" >"$dir/deal-heavy-tests.txt"
	awk -F '\t' -v k="$k" '$1 == k {print $2}' "$dir/deal-packages.txt" >"$dir/my-packages.txt"
	awk -F '\t' -v k="$k" '$1 == k {print $2}' "$dir/deal-heavy-tests.txt" >"$dir/my-heavy-tests.txt"
	awk -F '\t' -v n="$n" '$1 != n {print $2}' "$dir/deal-heavy-tests.txt" >"$dir/others-heavy-tests.txt"
	{
		echo "shard $k/$n"
		echo "packages: $(wc -l <"$dir/my-packages.txt") of $(($(wc -l <"$dir/packages.txt") - 1)) (+ $heavy split by test)"
		if [ "$k" -lt "$n" ]; then
			echo "$heavy: $(wc -l <"$dir/my-heavy-tests.txt") of $(wc -l <"$dir/heavy-tests.txt") top-level tests (-run)"
		else
			echo "$heavy: every test but the $(wc -l <"$dir/others-heavy-tests.txt") of shards 1..$((n - 1)) (-skip; $(wc -l <"$dir/my-heavy-tests.txt") listed)"
		fi
	} | tee "$dir/plan.txt"
}

run() {
	local k=$1 n=$2 dir=$3
	plan "$k" "$n" "$dir"
	local heavy base
	heavy=$(cat "$dir/heavy.txt")
	base=$(make -s -n test-integration TEST_TIMEOUT="${TEST_TIMEOUT:-40m}")
	[[ $base == *" ./..." && $base != *$'\n'* ]] || die "unexpected make test-integration command: $base"
	local -a gotest pkgs heavy_args
	read -ra gotest <<<"${base% ./...}"
	# shellcheck disable=SC2207 # one Go import path or test name per line, no spaces
	pkgs=($(cat "$dir/my-packages.txt"))
	if [ "$k" -lt "$n" ]; then
		# shellcheck disable=SC2207
		heavy_args=($(cat "$dir/my-heavy-tests.txt"))
		[ ${#heavy_args[@]} -gt 0 ] && heavy_args=(-run "$(alt "${heavy_args[@]}")")
	else
		# shellcheck disable=SC2207
		heavy_args=($(cat "$dir/others-heavy-tests.txt"))
		[ ${#heavy_args[@]} -gt 0 ] && heavy_args=(-skip "$(alt "${heavy_args[@]}")")
	fi
	echo "${gotest[*]} <${#pkgs[@]} packages>"
	echo "${gotest[*]} ${heavy_args[0]:-} <$(wc -l <"$dir/my-heavy-tests.txt") tests> $heavy"

	# The two go test commands run side by side (as -p 2 would run two
	# packages); each stream is kept apart for the report and the proof.
	local p1="" p2="" rc=0
	if [ ${#pkgs[@]} -gt 0 ]; then
		("${gotest[@]}" "${pkgs[@]}" | tee "$dir/packages.json" | "$scripts/test-report.sh" live) &
		p1=$!
	fi
	if [ "$k" -eq "$n" ] || [ -s "$dir/my-heavy-tests.txt" ]; then
		("${gotest[@]}" "${heavy_args[@]}" "$heavy" | tee "$dir/heavy.json" | "$scripts/test-report.sh" live) &
		p2=$!
	fi
	if [ -n "$p1" ]; then wait "$p1" || rc=1; fi
	if [ -n "$p2" ]; then wait "$p2" || rc=1; fi
	results "$dir"
	return "$rc"
}

# results DIR: DIR/results.tsv, one line per package seen (PKG - seen) and
# per package or top-level test result (PKG TEST|- pass|fail|skip).
results() {
	local dir=$1
	cat "$dir"/*.json 2>/dev/null |
		jq -Rr 'fromjson? | select(.Package != null)
			| if (.Action == "pass" or .Action == "fail" or .Action == "skip") and ((.Test // "") | contains("/") | not)
				then "\(.Package)\t\(.Test // "-")\t\(.Action)" else "\(.Package)\t-\tseen" end' |
		LC_ALL=C sort -u >"$dir/results.tsv"
}

verify() {
	local n=$1 dir=$2 k bad=0
	local ref="$dir/test-shard-1"
	for k in $(seq 1 "$n"); do
		[ -s "$dir/test-shard-$k/results.tsv" ] || die "shard $k: no results.tsv"
		for f in packages.txt heavy.txt heavy-tests.txt deal-packages.txt deal-heavy-tests.txt; do
			cmp -s "$ref/$f" "$dir/test-shard-$k/$f" || die "shard $k: $f differs from shard 1 (the shards planned different trees or weights)"
		done
	done
	local heavy all
	heavy=$(cat "$ref/heavy.txt")
	all=$(for k in $(seq 1 "$n"); do awk -v k="$k" '{print k "\t" $0}' "$dir/test-shard-$k/results.tsv"; done)

	# 1. Every package of go list ./... ran: cmd/koro in at least one shard,
	#    every other package in exactly one.
	local seen
	seen=$(awk -F '\t' '$4 == "seen" {print $2 "\t" $1}' <<<"$all" | LC_ALL=C sort -u | cut -f1 | uniq -c | awk '{print $2 "\t" $1}')
	while read -r pkg; do
		c=$(awk -F '\t' -v p="$pkg" '$1 == p {print $2}' <<<"$seen")
		if [ -z "$c" ]; then
			echo "::error::package $pkg ran in no shard"
			bad=1
		elif [ "$pkg" != "$heavy" ] && [ "$c" != 1 ]; then
			echo "::error::package $pkg ran in $c shards"
			bad=1
		fi
	done <"$ref/packages.txt"
	# ... and nothing else ran.
	if extra=$(cut -f1 <<<"$seen" | LC_ALL=C sort | LC_ALL=C comm -23 - "$ref/packages.txt") && [ -n "$extra" ]; then
		echo "::error::packages outside go list ./... ran: $extra"
		bad=1
	fi

	# 2. Every top-level test ran in exactly one shard (none twice).
	local tests dup
	tests=$(awk -F '\t' '$3 != "-" && $4 != "seen" {print $2 "\t" $3 "\t" $1 "\t" $4}' <<<"$all" | LC_ALL=C sort)
	if dup=$(cut -f1,2 <<<"$tests" | uniq -d) && [ -n "$dup" ]; then
		echo "::error::top-level tests that ran in more than one shard:"
		echo "$dup"
		bad=1
	fi
	# 3. Every declared cmd/koro test ran (the -run/-skip regexps match).
	local missing
	if missing=$(awk -F '\t' -v p="$heavy" '$1 == p {print $2}' <<<"$tests" | LC_ALL=C sort -u | LC_ALL=C comm -13 - "$ref/heavy-tests.txt") && [ -n "$missing" ]; then
		echo "::error::declared $heavy tests that ran in no shard:"
		echo "$missing"
		bad=1
	fi
	# 4. No failure (the shard jobs already failed if there was one).
	if failed=$(awk -F '\t' '$4 == "fail"' <<<"$tests") && [ -n "$failed" ]; then
		echo "::error::failed tests:"
		echo "$failed"
		bad=1
	fi

	{
		echo "### test-integration: $n shards"
		echo
		echo "| shard | packages | top-level tests | of them $heavy |"
		echo "|---|---|---|---|"
		for k in $(seq 1 "$n"); do
			echo "| $k | $(awk -F '\t' -v k="$k" '$1 == k && $4 == "seen"' <<<"$all" | cut -f2 | LC_ALL=C sort -u | wc -l) |" \
				"$(awk -F '\t' -v k="$k" '$3 == k' <<<"$tests" | wc -l) |" \
				"$(awk -F '\t' -v k="$k" -v p="$heavy" '$3 == k && $1 == p' <<<"$tests" | wc -l) |"
		done
		echo
		echo "go list ./...: $(wc -l <"$ref/packages.txt") packages; $(wc -l <<<"$tests") top-level test results;" \
			"$(wc -l <"$ref/heavy-tests.txt") declared $heavy tests."
		if [ "$bad" = 0 ]; then
			echo "Coverage proof: every package ran ($heavy split by test, every other package in one shard), no top-level test ran twice, every declared $heavy test ran."
		else
			echo "Coverage proof FAILED: see the job log."
		fi
	} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
	[ "$bad" = 0 ] || die "the shards do not add up to make test-integration"
	echo "coverage proof: OK"
}

case "${1:-}" in
plan) plan "$2" "$3" "$4" ;;
run) run "$2" "$3" "$4" ;;
verify) verify "$2" "$3" ;;
*)
	echo "usage: $0 plan|run K N DIR | verify N DIR" >&2
	exit 2
	;;
esac
