\getenv runtime_password BEACON_RUNTIME_PASSWORD
BEGIN;
CREATE ROLE beacon_owner NOLOGIN;
CREATE ROLE beacon_runtime LOGIN PASSWORD :'runtime_password';
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
ALTER SCHEMA beacon_local OWNER TO beacon_owner;

ALTER TABLE beacon_local.operations
    ADD COLUMN admitted_schema_version smallint NOT NULL DEFAULT 1;
CREATE TABLE beacon_local.schema_version (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    version smallint NOT NULL CHECK (version > 0)
);
INSERT INTO beacon_local.schema_version (version) VALUES (2);

ALTER TABLE beacon_local.schema_version OWNER TO beacon_owner;
ALTER TABLE beacon_local.operations OWNER TO beacon_owner;
ALTER TABLE beacon_local.approvals OWNER TO beacon_owner;
ALTER TABLE beacon_local.events OWNER TO beacon_owner;
GRANT USAGE ON SCHEMA beacon_local TO beacon_runtime;
GRANT SELECT, INSERT, UPDATE ON beacon_local.operations, beacon_local.approvals TO beacon_runtime;
GRANT SELECT, INSERT ON beacon_local.events TO beacon_runtime;
GRANT SELECT ON beacon_local.schema_version TO beacon_runtime;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA beacon_local TO beacon_runtime;
COMMIT;
