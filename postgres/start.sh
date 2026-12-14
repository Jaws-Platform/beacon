#!/usr/bin/env bash
set -Eeuo pipefail
source /app/storage_guard.sh
source /app/postgres/release_schema.sh
storage_postgres_binary

export PGDATA=/database/pgdata
export POSTGRES_INITDB_ARGS='--auth-host=scram-sha-256 --auth-local=peer'
export POSTGRES_HOST_AUTH_METHOD=scram-sha-256
export POSTGRES_USER=postgres

storage_hard_nfs /proc/mounts /database
case "${BEACON_STORAGE_MODE:-}" in
  bootstrap)
    [[ ! -e "$PGDATA" && ! -L "$PGDATA" && ! -e /database/installation && ! -L /database/installation ]]
    : "${POSTGRES_PASSWORD:?bootstrap requires the owner password}" "${BEACON_RUNTIME_PASSWORD:?bootstrap requires the API password}"
    ;;
  reopen)
    permit=$(mktemp)
    printf '%s\n' "${BEACON_POSTGRES_SYSTEM_ID:?expected PostgreSQL system identifier required}" > "$permit"
    storage_database_identity /database "${BEACON_INSTALLATION:?installation required}" "$permit"
    rm -f "$permit"
    ;;
  *) echo 'PostgreSQL requires explicit bootstrap or reopen' >&2; exit 78 ;;
esac

# The owner clears this grant only after positively verifying the old task stopped.
/usr/local/bin/beacon storage claim
if [[ $BEACON_STORAGE_MODE == bootstrap ]]; then
    printf '%s\n' "${BEACON_INSTALLATION:?installation required}" > /database/installation
else
    release_schema_add # A new database gets it from initialize.sh.
fi
exec docker-entrypoint.sh postgres -c listen_addresses=127.0.0.1 -c fsync=on -c synchronous_commit=on \
    -c archive_mode=on -c archive_timeout=300 \
    -c 'archive_command=/usr/local/bin/beacon storage archive %p %f'
