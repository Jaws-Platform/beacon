#!/usr/bin/env bash
# Run the black-box suite against the Go controller and against the Python
# controller of the last Python release, including the handoffs in both directions on
# one database. The baseline is exported from git into .baseline/ and never
# built into an image.
set -euo pipefail

baseline=${BEACON_BASELINE_COMMIT:-5af0e05f7302d0de35e28132c6d2800a89e75de9} # v0.9.1
root=$(cd "$(dirname "$0")/.." && pwd)
source="$root/.baseline/$baseline"
python=${PYTHON:-python3}

if ! git -C "$root" cat-file -e "$baseline^{commit}" 2> /dev/null; then
    git -C "$root" fetch --quiet origin "$baseline"
fi
if [[ ! -f "$source/beacon.py" ]]; then
    mkdir -p "$source"
    git -C "$root" archive "$baseline" | tar -x -C "$source"
fi
if [[ ! -x "$root/.baseline/venv/bin/python" ]]; then
    "$python" -m venv "$root/.baseline/venv"
    "$root/.baseline/venv/bin/pip" install --quiet --disable-pip-version-check --only-binary=:all: \
        --require-hashes -r "$source/requirements.txt"
fi
# The Python controller loads libpq directly.
"$root/.baseline/venv/bin/python" -c 'import ctypes, ctypes.util; ctypes.CDLL(ctypes.util.find_library("pq") or "libpq.so.5")' 2> /dev/null || {
    echo "The Python baseline needs libpq (Debian and Ubuntu: libpq5)" >&2
    exit 1
}

export BEACON_TEST_BASELINE="$source" BEACON_TEST_PYTHON="$root/.baseline/venv/bin/python" BEACON_TEST_REQUIRE_POSTGRES=1
cd "$root"
exec bash tests/with_postgres.sh "${GO:-go}" test -count=1 -v -run "${RUN:-.}" ./tests/acceptance/
