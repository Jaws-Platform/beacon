#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/../rehearsal/storage_guard.sh"

postgres() { printf '%s\n' "${fixture_version:?}"; }

fixture_version='postgres (PostgreSQL) 15.14 (Debian 15.14-1.pgdg13+1)'
storage_postgres_binary

for fixture_version in 'postgres (PostgreSQL) 19.0' 'postgres (PostgreSQL) 150.0' 'unexpected output'; do
    if storage_postgres_binary; then
        printf 'Unexpected acceptance of %s\n' "$fixture_version" >&2
        exit 1
    else
        test "$?" -eq 78
    fi
done
