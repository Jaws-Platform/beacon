-- Additive, opt-in. Existing release tables and managed schema versions
-- remain untouched. Only bootstrap may run DDL.
CREATE SCHEMA IF NOT EXISTS beacon_gpu;
CREATE TABLE IF NOT EXISTS beacon_gpu.migration (
 singleton boolean PRIMARY KEY CHECK(singleton), version integer NOT NULL
);
INSERT INTO beacon_gpu.migration VALUES(true,1) ON CONFLICT DO NOTHING;
CREATE SEQUENCE IF NOT EXISTS beacon_gpu.queue;
CREATE TABLE IF NOT EXISTS beacon_gpu.approvals(
 project text NOT NULL, request text NOT NULL, decision text UNIQUE NOT NULL,
 evidence bytea NOT NULL, PRIMARY KEY(project,request)
);
CREATE TABLE IF NOT EXISTS beacon_gpu.admissions(
 id uuid PRIMARY KEY, project text NOT NULL, request text NOT NULL, receipt bytea NOT NULL,
 UNIQUE(project,request), FOREIGN KEY(project,request) REFERENCES beacon_gpu.approvals
);
CREATE TABLE IF NOT EXISTS beacon_gpu.current(
 id uuid PRIMARY KEY REFERENCES beacon_gpu.admissions, project text NOT NULL,
 fifo bigint UNIQUE NOT NULL, version bigint NOT NULL CHECK(version>0),
 slot boolean NOT NULL, due bigint, projection bytea NOT NULL
);
CREATE INDEX IF NOT EXISTS gpu_due ON beacon_gpu.current(due,fifo) WHERE due IS NOT NULL;
CREATE INDEX IF NOT EXISTS gpu_active ON beacon_gpu.current(project,fifo) WHERE due IS NOT NULL;
CREATE TABLE IF NOT EXISTS beacon_gpu.history(
 id uuid REFERENCES beacon_gpu.admissions, version bigint NOT NULL,
 event bytea NOT NULL, evidence bytea NOT NULL, PRIMARY KEY(id,version)
);
CREATE TABLE IF NOT EXISTS beacon_gpu.outbox(
 id uuid, version bigint, PRIMARY KEY(id,version),
 FOREIGN KEY(id,version) REFERENCES beacon_gpu.history
);
CREATE TABLE IF NOT EXISTS beacon_gpu.attempts(
 id uuid REFERENCES beacon_gpu.admissions, ordinal integer CHECK(ordinal>0),
 correlation text UNIQUE NOT NULL, request bytea NOT NULL, PRIMARY KEY(id,ordinal)
);
CREATE TABLE IF NOT EXISTS beacon_gpu.passes(
 id uuid PRIMARY KEY REFERENCES beacon_gpu.admissions, project text NOT NULL, scope text NOT NULL,
 accepted bigint NOT NULL, evidence bytea NOT NULL
);
CREATE INDEX IF NOT EXISTS gpu_pass ON beacon_gpu.passes(project,scope,accepted DESC);


-- Grants for a deployed runtime remain a separate installation decision.
-- Guard immutable evidence against accidental updates from any controller.
CREATE OR REPLACE FUNCTION beacon_gpu.refuse_rewrite() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'GPU evidence is append only';
END
$$;
DO $$
DECLARE target text;
BEGIN
 FOREACH target IN ARRAY ARRAY['approvals','admissions','history','attempts','passes'] LOOP
  EXECUTE format('CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON beacon_gpu.%I FOR EACH STATEMENT EXECUTE FUNCTION beacon_gpu.refuse_rewrite()',target);
 END LOOP;
END
$$;
