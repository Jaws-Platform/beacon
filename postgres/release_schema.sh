# shellcheck shell=bash
# Sourced by the entrypoint. Adds Beacon's release schema to an existing
# database as its owner, before the controller can connect.

# The server runs on a private socket and without TCP. The task's health probe
# uses TCP, so the controller waits until the real server starts.
release_schema_add() {
    local sockets status=0 stopping=''
    sockets=$(mktemp -d)
    # This shell is the task's first process, which ignores signals that it does
    # not trap. Bash runs the trap when the command in progress ends.
    trap 'stopping=1' TERM INT
    if ! pg_ctl --silent --wait --timeout=90 --pgdata="$PGDATA" --options="-c listen_addresses='' \
        -c unix_socket_directories=$sockets -c fsync=on -c synchronous_commit=on -c archive_mode=on -c archive_timeout=300 \
        -c archive_command='/usr/local/bin/beacon storage archive %p %f'" start; then
        echo 'Database startup denied: PostgreSQL did not start to add the release schema' >&2
        status=1
    elif ! psql --no-psqlrc --quiet --set ON_ERROR_STOP=1 --host "$sockets" --username postgres --dbname postgres \
        --file "${RELEASE_SCHEMA:-/app/release.sql}"; then
        echo 'Database startup denied: the release schema could not be added. Existing data is unchanged' >&2
        status=1
    fi
    if pg_ctl --silent --pgdata="$PGDATA" status > /dev/null 2>&1 &&
        ! pg_ctl --silent --wait --timeout=90 --pgdata="$PGDATA" --mode=fast stop; then
        echo 'Database startup denied: PostgreSQL did not stop after adding the release schema' >&2
        status=1
    fi
    rm -rf -- "$sockets"
    trap - TERM INT
    if [[ -n $stopping ]]; then
        echo 'Stopped before the database started, as asked' >&2
        return 143
    fi
    return "$status"
}
