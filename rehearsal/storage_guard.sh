# shellcheck shell=bash
# Sourced by the PostgreSQL entrypoint before it writes to /database.
readonly STORAGE_POSTGRES_MAJOR=15

storage_postgres_binary() {
    local version
    if ! version=$(postgres --version) ||
       [[ "$version" != "postgres (PostgreSQL) ${STORAGE_POSTGRES_MAJOR}."* ]]; then
        printf 'Database startup denied: PostgreSQL server major must be %s\n' "$STORAGE_POSTGRES_MAJOR" >&2
        return 78
    fi
}

storage_hard_nfs() {
    local mounts=$1 mountpoint=$2
    if ! awk -v path="$mountpoint" '
        $2 == path {
            count++
            if ($3 ~ /^nfs4?$/ && $4 ~ /(^|,)hard(,|$)/ && $4 !~ /(^|,)(ro|soft|softerr|softreval)(,|$)/) {
                type=$3; options=$4
            }
        }
        END {
            if (count != 1 || type == "") exit 1
            print "Verified database mount: " type " " options
        }
    ' "$mounts"; then
        echo 'Database startup denied: exact hard NFS mount is missing' >&2
        return 78
    fi
}

storage_database_identity() {
    local volume=$1 installation=$2 permit=$3 expected control actual
    if [[ ! -f "$volume/installation" || ! -f "$volume/pgdata/PG_VERSION" || -L "$volume/installation" ||
          -L "$volume/pgdata" || -L "$volume/pgdata/PG_VERSION" || -L "$volume/pgdata/global" ||
          -L "$volume/pgdata/global/pg_control" ]] ||
       [[ $(cat "$volume/installation") != "$installation" || $(cat "$volume/pgdata/PG_VERSION") != "$STORAGE_POSTGRES_MAJOR" ]]; then
        echo 'Database startup denied: installation marker or PostgreSQL major version differs' >&2
        return 78
    fi
    if ! expected=$(cat "$permit") || [[ ! "$expected" =~ ^[1-9][0-9]{0,19}$ ]] ||
       ! control=$(LC_ALL=C pg_controldata "$volume/pgdata" 2>&1) || [[ "$control" == *WARNING* ]]; then
        echo 'Database startup denied: PostgreSQL system identity is unavailable' >&2
        return 78
    fi
    actual=$(awk -F ': *' '$1 == "Database system identifier" { print $2 }' <<< "$control")
    if [[ "$actual" != "$expected" ]]; then
        echo 'Database startup denied: PostgreSQL system identifier differs' >&2
        return 78
    fi
    echo 'Verified retained PostgreSQL identity before startup'
}
