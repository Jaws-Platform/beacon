#!/usr/bin/env bash
set -Eeuo pipefail
psql --no-psqlrc -v ON_ERROR_STOP=1 --username postgres --dbname postgres \
    -f /app/local_schema.sql -f /app/postgres/initialize.sql -f /app/release.sql
