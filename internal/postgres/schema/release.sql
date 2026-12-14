-- The release engine's own schema, version 1. The PostgreSQL image applies
-- this file as the database owner at every start, before the controller can
-- connect. It is additive: beacon_local is untouched, so an earlier image can
-- start on the same database. It is one statement, so it applies whole or not
-- at all, and it leaves a schema that exists as it is, whatever its version.
DO $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('jaws:beacon_release:schema'));
    IF to_regclass('beacon_release.migration') IS NOT NULL THEN
        RETURN;
    END IF;

    CREATE SCHEMA beacon_release AUTHORIZATION beacon_owner;

    CREATE TABLE beacon_release.migration (
        singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
        version integer NOT NULL CHECK (version > 0)
    );
    INSERT INTO beacon_release.migration (version) VALUES (1);

    CREATE TABLE beacon_release.releases (
        project text NOT NULL,
        release_id uuid NOT NULL,
        deployment text NOT NULL,
        request_id text NOT NULL,
        status text NOT NULL,
        due timestamptz,
        record jsonb NOT NULL,
        created_at timestamptz NOT NULL,
        PRIMARY KEY (project, release_id),
        UNIQUE (project, request_id)
    );
    CREATE UNIQUE INDEX one_open_release ON beacon_release.releases (project, deployment)
        WHERE status IN ('running', 'waiting', 'held');
    CREATE INDEX releases_due ON beacon_release.releases (project, deployment, due) WHERE due IS NOT NULL;

    CREATE TABLE beacon_release.events (
        sequence bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
        project text NOT NULL,
        release_id uuid NOT NULL,
        type text NOT NULL,
        detail jsonb NOT NULL,
        created_at timestamptz NOT NULL,
        FOREIGN KEY (project, release_id) REFERENCES beacon_release.releases
    );
    CREATE INDEX events_release ON beacon_release.events (project, release_id, sequence);

    CREATE TABLE beacon_release.last_good (
        project text NOT NULL,
        deployment text NOT NULL,
        stage text NOT NULL,
        image text NOT NULL,
        release_id uuid NOT NULL,
        passed_at timestamptz NOT NULL,
        PRIMARY KEY (project, deployment, stage)
    );

    ALTER TABLE beacon_release.migration OWNER TO beacon_owner;
    ALTER TABLE beacon_release.releases OWNER TO beacon_owner;
    ALTER TABLE beacon_release.events OWNER TO beacon_owner;
    ALTER TABLE beacon_release.last_good OWNER TO beacon_owner;
    GRANT USAGE ON SCHEMA beacon_release TO beacon_runtime;
    GRANT SELECT ON beacon_release.migration TO beacon_runtime;
    GRANT SELECT, INSERT, UPDATE ON beacon_release.releases, beacon_release.last_good TO beacon_runtime;
    GRANT SELECT, INSERT ON beacon_release.events TO beacon_runtime;
END
$$;
