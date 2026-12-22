#!/usr/bin/env bash
# Puts the official k6 release on the PATH of the later steps of a GitHub
# job. The one place that pins it (version + SHA-256), for loadtest.yml and
# for the pull request job loadtest-prep of ci.yml.
set -euo pipefail
version=2.3.0
sha256=39c3117b6af817592dcd0ce4242105c0a7af10948c2a425306f0be8f7a8a8ab1
name="k6-v$version-linux-amd64"
tgz="${RUNNER_TEMP:?}/k6.tar.gz"
"$(dirname "$0")/../.github/scripts/fetch-tool.sh" "https://github.com/grafana/k6/releases/download/v$version/$name.tar.gz" "$sha256" "$tgz"
tar -xzf "$tgz" -C "$RUNNER_TEMP"
echo "$RUNNER_TEMP/$name" >>"${GITHUB_PATH:?}"
echo "K6_VERSION=$version" >>"${GITHUB_ENV:?}"
"$RUNNER_TEMP/$name/k6" version
