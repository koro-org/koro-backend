#!/usr/bin/env bash
# Fills the running load test stack (loadtest/compose.yaml; PostgreSQL,
# Redis, Mailpit and SeaweedFS healthy, image koro-loadtest:local built):
# buckets, migrations, reference + demo seed, prep.sql, the students k6 signs
# in as, and the generated list volume.
#
#   prepare.sh STUDENTS_JSON LIST_ROWS
#
# loadtest.yml and the pull request job loadtest-prep (ci.yml) run this same
# file: what a pull request tries is what the load test does.
set -euo pipefail
students=${1:?students json}
rows=${2:?list rows}
cd "$(dirname "$0")/.."
export COMPOSE_FILE=loadtest/compose.yaml COMPOSE_PROFILES=setup

sql() { docker compose exec -T postgres psql -U postgres -d koro -v ON_ERROR_STOP=1 "$@"; }

docker compose run --rm seaweedfs-buckets
docker compose run --rm migrate
docker compose run --rm seed-reference
docker compose run --rm seed-demo | tail -n 40
sql -q -f - <loadtest/prep.sql
sql -At -f - <loadtest/students.sql >"$students"
echo "demo students for k6: $(jq length "$students")"
if [ "$rows" != 0 ]; then
	sql -q -At -v events="$rows" -v clubs="$((rows / 10))" -f - <loadtest/bulk.sql
fi
