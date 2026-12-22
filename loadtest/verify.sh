#!/usr/bin/env bash
# Runs k6's setup and a few iterations of every scenario against the
# prepared stack (profile verify of k6/lib/config.js) and fails when setup
# throws or an answer is not the expected one. Measures nothing.
#
#   verify.sh STUDENTS_JSON OUT_DIR LIST_ROWS
set -euo pipefail
students=${1:?students json}
out=${2:?output directory}
rows=${3:?list rows}
cd "$(dirname "$0")/.."

status=0
k6 run --quiet --no-color -e PROFILE=verify -e STUDENTS_FILE="$students" -e SUMMARY_DIR="$out" \
	-e LIST_ROWS="$rows" loadtest/k6/main.js || status=$?
case "$status" in
0) echo "load test preparation and scenarios: every answer as expected" ;;
107) echo "::error::the load test's setup failed (loadtest/k6/lib/setup.js); the error is above. A change of the API it walks through needs the same change there." ;;
99) echo "::error::a load test scenario got an unexpected answer (loadtest/k6/lib/scenarios.js); see \"Kalan check'ler\" and \"Eşikler\" above" ;;
*) echo "::error::k6 exited with $status" ;;
esac
exit "$status"
