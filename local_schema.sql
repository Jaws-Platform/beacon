SELECT pg_advisory_xact_lock(hashtext('jaws:beacon_local:schema'));

CREATE SCHEMA IF NOT EXISTS beacon_local;

CREATE TABLE IF NOT EXISTS beacon_local.operations (
    project text NOT NULL,
    operation_id uuid NOT NULL,
    request_id text NOT NULL,
    digest text NOT NULL,
    attempt_id uuid NOT NULL UNIQUE,
    status text NOT NULL CHECK (status IN ('admitted','deploying','baking','awaiting_approval','completed')),
    hold_reason text,
    next_check_at timestamptz,
    provider_action_id text,
    healthy_since timestamptz,
    last_observed_at timestamptz,
    claim_version bigint NOT NULL DEFAULT 0,
    claim_action text CHECK (claim_action IN ('deploy','reconcile_deploy','observe','verify_approval')),
    claim_approval_id bigint,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (project, operation_id),
    UNIQUE (project, request_id),
    CHECK ((status = 'completed') = (next_check_at IS NULL))
);

CREATE INDEX IF NOT EXISTS local_operations_due
    ON beacon_local.operations (project, next_check_at, operation_id)
    WHERE next_check_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS beacon_local.approvals (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    project text NOT NULL,
    operation_id uuid NOT NULL,
    payload text NOT NULL,
    signature text NOT NULL,
    verification text CHECK (verification IN ('valid','invalid','wrong_attempt')),
    FOREIGN KEY (project, operation_id) REFERENCES beacon_local.operations (project, operation_id),
    UNIQUE (project, operation_id, payload, signature)
);

CREATE TABLE IF NOT EXISTS beacon_local.events (
    sequence bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    project text NOT NULL,
    operation_id uuid NOT NULL,
    type text NOT NULL,
    detail jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY (project, operation_id) REFERENCES beacon_local.operations (project, operation_id)
);

CREATE INDEX IF NOT EXISTS local_events_operation
    ON beacon_local.events (project, operation_id, sequence);

-- Upgrade existing local stores and keep their operation and event history.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_attribute
        WHERE attrelid = 'beacon_local.operations'::regclass
          AND attname = 'cancel_requested_at' AND NOT attisdropped
    ) THEN
        ALTER TABLE beacon_local.operations
            ADD COLUMN cancel_requested_at timestamptz,
            DROP CONSTRAINT operations_status_check,
            DROP CONSTRAINT operations_check,
            ADD CONSTRAINT operations_status_check
                CHECK (status IN ('admitted','deploying','baking','awaiting_approval','completed','cancelling','cancelled')),
            ADD CONSTRAINT operations_schedule_check
                CHECK ((status IN ('completed','cancelled')) = (next_check_at IS NULL)),
            ADD CONSTRAINT operations_cancellation_check
                CHECK ((status IN ('cancelling','cancelled')) = (cancel_requested_at IS NOT NULL));
    END IF;
END
$$;
