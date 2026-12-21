#!/usr/bin/env bash
set +x
set -euo pipefail
umask 077

exec python3 "$(dirname -- "${BASH_SOURCE[0]}")/live-ci-worker.py" "$@"
