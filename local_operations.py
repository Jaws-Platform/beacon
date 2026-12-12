"""Durable operation transitions for the first local deployment slice."""

import base64
import hashlib
import json
from datetime import datetime, timedelta, timezone
from uuid import uuid4


class OperationError(RuntimeError):
    def __init__(self, status, code):
        super().__init__(code)
        self.status = status
        self.code = code


SSM_RUN_TIMEOUT = timedelta(minutes=20)
SSM_HELD = "ssm_qualification_timed_out"
SSM_FAILED = "ssm_gate_failed"


PUBLIC_FIELDS = (
    "project", "operation_id", "request_id", "digest", "attempt_id", "status",
    "hold_reason", "next_check_at", "provider_action_id", "healthy_since", "last_observed_at",
    "cancel_requested_at",
)


def now_utc():
    return datetime.now(timezone.utc)


def timestamp(value):
    return datetime.fromisoformat(value) if value else None


class Operations:
    def __init__(self, database, settings, schema_build=None):
        self.database = database
        self.schema_build = schema_build
        self.project = settings.project
        self.poll_interval = timedelta(seconds=settings.poll_seconds)
        self.bake_interval = timedelta(seconds=settings.bake_seconds)
        self.max_gap = timedelta(seconds=settings.max_observation_gap_seconds)
        self.claim_interval = timedelta(seconds=settings.claim_seconds)
        self.legacy_admission_guard = settings.legacy_admission_guard_enabled

    def _row(self, run, operation_id, for_update=False):
        sql = "SELECT * FROM beacon_local.operations WHERE project = $1 AND operation_id = $2"
        rows = run(sql + (" FOR UPDATE" if for_update else ""), self.project, operation_id)
        if not rows:
            raise OperationError(404, "operation_not_found")
        return rows[0]

    def _event(self, run, operation_id, event_type, **detail):
        run("""
            INSERT INTO beacon_local.events (project, operation_id, type, detail)
            VALUES ($1, $2, $3, $4)
            """, self.project, operation_id, event_type, json.dumps(detail))

    def _serialize(self, row):
        return {key: row[key] for key in PUBLIC_FIELDS}

    def _admission(self, run, operation_id):
        events = run("""
            SELECT detail FROM beacon_local.events
            WHERE project = $1 AND operation_id = $2 AND type = 'admitted'
            ORDER BY sequence LIMIT 1
            """, self.project, operation_id)
        return json.loads(events[0]["detail"]) if events else {}

    def _reserve_ssm_slot(self, run, request_id):
        run("SELECT pg_advisory_xact_lock(hashtext($1), hashtext('jaws-private-ssm'))", self.project)
        if run("""SELECT 1 FROM (
                    SELECT DISTINCT ON (operation_id) detail FROM beacon_local.events
                    WHERE project = $1 AND type = 'promotion_execution_state' ORDER BY operation_id, sequence DESC
                  ) AS promotion WHERE promotion.detail->>'state' IN ('active','held')
                    AND NOT EXISTS (SELECT 1 FROM beacon_local.operations WHERE project = $1 AND request_id = $2)
                """, self.project, request_id):
            raise OperationError(409, "production_execution_must_be_reconciled")
        if run("""
                SELECT 1 FROM beacon_local.operations AS operation
                WHERE operation.project = $1 AND operation.request_id <> $2
                  AND operation.next_check_at IS NOT NULL
                  AND EXISTS (SELECT 1 FROM beacon_local.events AS event
                              WHERE event.project = operation.project AND event.operation_id = operation.operation_id
                                AND event.type = 'admitted' AND event.detail ? 'ssm_scope')
                  AND NOT EXISTS (SELECT 1 FROM beacon_local.operations AS original
                                  WHERE original.project = $1 AND original.request_id = $2)
                """, self.project, request_id):
            raise OperationError(409, "ssm_run_already_active")

    def submit(self, request_id, digest, *, actor="submitter", publication=None, ssm_scope=None):
        operation_id, attempt_id = str(uuid4()), str(uuid4())
        with self.database.transaction() as run:
            if self.legacy_admission_guard and run("""
                SELECT 1 FROM beacon_legacy.items WHERE project = $1 AND request_id = $2 AND kind = 'release'
            """, self.project, request_id):
                raise OperationError(409, "legacy_request_id_reserved")
            if ssm_scope is not None:
                self._reserve_ssm_slot(run, request_id)
            created = run("""
                INSERT INTO beacon_local.operations (project, operation_id, request_id, digest,
                                                     attempt_id, status, next_check_at, hold_reason)
                VALUES ($1, $2, $3, $4, $5, 'admitted', clock_timestamp(), $6)
                ON CONFLICT (project, request_id) DO NOTHING RETURNING *
                """, self.project, operation_id, request_id, digest, attempt_id,
                "dispatch_paused" if publication is not None and ssm_scope is None else None)
            if created:
                if self.schema_build == 2:
                    run("""UPDATE beacon_local.operations SET admitted_schema_version = 2
                           WHERE project = $1 AND operation_id = $2""", self.project, operation_id)
                detail = {"publication": publication} if publication is not None else {}
                scope = {"ssm_scope": ssm_scope} if ssm_scope is not None else {}
                self._event(run, operation_id, "admitted", actor=actor, request_id=request_id,
                            digest=digest, attempt_id=attempt_id, **detail, **scope)
                return 201, self._serialize(created[0]) | detail
            original = run("SELECT * FROM beacon_local.operations WHERE project = $1 AND request_id = $2",
                           self.project, request_id)[0]
            if digest != original["digest"]:
                raise OperationError(409, "request_intent_conflict")
            stored = self._admission(run, original["operation_id"]).get("publication")
            if stored != publication:
                raise OperationError(409, "request_intent_conflict")
            detail = {"publication": stored} if stored is not None else {}
            return 200, self._serialize(original) | detail

    def lookup(self, operation_id):
        with self.database.transaction() as run:
            operation = self._serialize(self._row(run, operation_id))
            rows = run("""
                SELECT detail FROM beacon_local.events
                WHERE project = $1 AND operation_id = $2 AND type = 'promotion_execution_state'
                ORDER BY sequence DESC LIMIT 1
                """, self.project, operation_id)
            if rows:
                detail = json.loads(rows[0]["detail"])
                # Keep Development status intact and never echo the approval or retry inputs.
                keys = ("state", "phase", "version", "execution_id", "forward_execution_id",
                        "due_at", "outcome", "evidence_digest")
                summary = {key: detail[key] for key in keys if key in detail}
                payload = base64.b64decode(detail["envelope"]["payload"], validate=True)
                summary["payload_sha256"] = hashlib.sha256(payload).hexdigest()
                if "retry" in detail:
                    retry = json.dumps(detail["retry"], sort_keys=True, separators=(",", ":")).encode()
                    summary["retry_sha256"] = hashlib.sha256(retry).hexdigest()
                operation["promotion"] = summary
            return operation

    def list(self):
        with self.database.transaction() as run:
            rows = run("""
                SELECT * FROM beacon_local.operations WHERE project = $1
                ORDER BY created_at DESC, operation_id DESC LIMIT 50
                """, self.project)
            return [self._serialize(row) for row in rows]

    def events(self, operation_id):
        with self.database.transaction() as run:
            self._row(run, operation_id)
            rows = run("""
                SELECT sequence, type, detail, created_at FROM beacon_local.events
                WHERE project = $1 AND operation_id = $2 ORDER BY sequence
                """, self.project, operation_id)
            return [{**row, "sequence": int(row["sequence"]), "detail": json.loads(row["detail"])} for row in rows]

    def record_held_promotion(self, run, binding):
        operation_id = binding["operation_id"]
        row = self._row(run, operation_id, for_update=True)
        development = binding["development"]
        if (binding["project"] != self.project or row["status"] != "completed"
                or row["next_check_at"] is not None or row["cancel_requested_at"]
                or row["digest"] != binding["digest"] or row["attempt_id"] != development["attempt_id"]):
            raise OperationError(409, "held_promotion_development_not_accepted")
        admission = self._admission(run, operation_id)
        if (not admission.get("ssm_scope") or admission.get("publication") != {
            "deployment": binding["deployment"], "policy_revision": development["policy_revision"],
            "source_repository": development["source_repository"],
            "evidence_digest": development["build_evidence_digest"],
        }):
            raise OperationError(409, "held_promotion_development_not_accepted")
        receipts = run("""
            SELECT detail FROM beacon_local.events
            WHERE project = $1 AND operation_id = $2 AND type = 'ssm_gate_passed'
            """, self.project, operation_id)
        observed = json.loads(receipts[0]["detail"]) if len(receipts) == 1 else {}
        if (observed.get("attempt_id"), observed.get("observed_digest"), observed.get("gate_outcome"),
                observed.get("gate_evidence_digest")) != (
                development["attempt_id"], binding["digest"], "passed", development["gate_evidence_digest"]):
            raise OperationError(409, "held_promotion_development_not_accepted")

        detail = {"binding": binding, "state": "awaiting_approval"}
        previous = run("""
            SELECT detail FROM beacon_local.events
            WHERE project = $1 AND operation_id = $2 AND type = 'promotion_stage_held'
            """, self.project, operation_id)
        if not previous:
            self._event(run, operation_id, "promotion_stage_held", **detail)
        elif len(previous) != 1 or json.loads(previous[0]["detail"]) != detail:
            raise OperationError(409, "held_promotion_binding_conflict")

    def due(self, *, ssm_scope=None):
        scope_test = "event.detail ? 'ssm_scope'"
        exists = "NOT EXISTS"
        params = (self.project,)
        if ssm_scope is not None:
            scope_test = "event.detail->'ssm_scope' = $2::jsonb"
            exists = "EXISTS"
            params += (json.dumps(ssm_scope),)
        with self.database.transaction() as run:
            return [row["operation_id"] for row in run(f"""
                SELECT operation_id FROM beacon_local.operations AS operation
                WHERE project = $1 AND next_check_at <= clock_timestamp()
                  AND hold_reason IS DISTINCT FROM 'dispatch_paused'
                  AND hold_reason IS DISTINCT FROM 'ssm_qualification_timed_out'
                  AND hold_reason IS DISTINCT FROM 'ssm_gate_failed'
                  AND {exists} (SELECT 1 FROM beacon_local.events AS event
                                 WHERE event.project = operation.project AND event.operation_id = operation.operation_id
                                   AND event.type = 'admitted' AND {scope_test})
                ORDER BY next_check_at, operation_id LIMIT 50
                """, *params)]

    def cancel(self, operation_id, *, actor="canceller"):
        with self.database.transaction() as run:
            row = self._row(run, operation_id, for_update=True)
            status = row["status"]
            if status == "completed":
                raise OperationError(409, "operation_completed")
            if row["cancel_requested_at"]:
                return (202 if status == "cancelling" else 200), self._serialize(row)

            self._event(run, operation_id, "cancel_requested", actor=actor, attempt_id=row["attempt_id"])
            if status == "deploying":
                # An issued launch claim may already have reached the provider. Its version and lease still apply.
                pending = run("""
                    UPDATE beacon_local.operations
                    SET status = 'cancelling', hold_reason = 'cancellation_pending',
                        cancel_requested_at = clock_timestamp()
                    WHERE project = $1 AND operation_id = $2 RETURNING *
                    """, self.project, operation_id)[0]
                return 202, self._serialize(pending)

            cancelled = self._finish_cancellation(run, row, row["provider_action_id"])
            return 200, self._serialize(cancelled)

    def _finish_cancellation(self, run, row, provider_action_id, observed_at=None):
        operation_id = row["operation_id"]
        cancelled = run("""
            UPDATE beacon_local.operations
            SET status = 'cancelled', hold_reason = NULL, next_check_at = NULL,
                cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()),
                provider_action_id = $3, last_observed_at = COALESCE($4, last_observed_at),
                claim_action = NULL, claim_approval_id = NULL
            WHERE project = $1 AND operation_id = $2 RETURNING *
            """, self.project, operation_id, provider_action_id, observed_at)[0]
        self._event(run, operation_id, "cancelled", attempt_id=row["attempt_id"],
                    provider_action_id=provider_action_id)
        return cancelled

    def add_approval(self, operation_id, payload, signature, *, actor="issuer"):
        with self.database.transaction() as run:
            row = self._row(run, operation_id, for_update=True)
            if row["status"] == "completed":
                raise OperationError(409, "operation_completed")
            if row["cancel_requested_at"]:
                raise OperationError(409, f"operation_{row['status']}")
            receipts = run("""
                INSERT INTO beacon_local.approvals (project, operation_id, payload, signature)
                VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING RETURNING id
                """, self.project, operation_id, payload, signature)
            if receipts:
                self._event(run, operation_id, "approval_received", actor=actor,
                            approval_id=int(receipts[0]["id"]))
                if row["status"] == "awaiting_approval" and not row["claim_action"]:
                    run("""
                        UPDATE beacon_local.operations SET next_check_at = clock_timestamp()
                        WHERE project = $1 AND operation_id = $2
                        """, self.project, operation_id)

    def claim(self, operation_id, *, ssm_scope=None):
        with self.database.transaction() as run:
            row = self._row(run, operation_id, for_update=True)
            if self._admission(run, operation_id).get("ssm_scope") != ssm_scope:
                return None
            now = now_utc()
            due = timestamp(row["next_check_at"])
            if due is None or due > now or row["hold_reason"] in ("dispatch_paused", SSM_HELD, SSM_FAILED):
                return None
            if ssm_scope is not None and now >= timestamp(row["created_at"]) + SSM_RUN_TIMEOUT:
                run("""
                    UPDATE beacon_local.operations SET hold_reason = $3, claim_action = NULL
                    WHERE project = $1 AND operation_id = $2
                    """, self.project, operation_id, SSM_HELD)
                self._event(run, operation_id, SSM_HELD, attempt_id=row["attempt_id"])
                return None

            approval = None
            status = row["status"]
            reason = row["hold_reason"]
            if status == "admitted":
                action, status = "deploy", "deploying"
            elif status in ("deploying", "cancelling"):
                # An expired launch claim can inspect the original provider attempt.
                action = "reconcile_deploy"
                if status == "deploying":
                    reason = "uncertain_deployment"
            elif status == "awaiting_approval":
                candidates = run("""
                    SELECT id, payload, signature FROM beacon_local.approvals
                    WHERE project = $1 AND operation_id = $2 AND verification IS NULL
                    ORDER BY id LIMIT 1
                    """, self.project, operation_id)
                approval = candidates[0] if candidates else None
                action = "verify_approval" if approval else "observe"
            else:
                action = "observe"

            claim_version = int(row["claim_version"]) + 1
            run("""
                UPDATE beacon_local.operations SET claim_version = $3, claim_action = $4, claim_approval_id = $5,
                    next_check_at = $6, status = $7, hold_reason = $8
                WHERE project = $1 AND operation_id = $2
                """, self.project, operation_id, claim_version, action, approval and approval["id"],
                now + self.claim_interval, status, reason)
            self._event(run, operation_id, "claimed", action=action, claim_version=claim_version,
                        attempt_id=row["attempt_id"])
            claim = {
                "action": action, "claim_version": claim_version, "attempt_id": row["attempt_id"],
                "digest": row["digest"], "operation_id": operation_id, "project": self.project,
                "approval": {key: approval[key] for key in ("payload", "signature")} if approval else None,
            }
            if ssm_scope is not None:
                claim["ssm_scope"] = ssm_scope
            return claim

    def report_ssm(self, operation_id, report, ssm_scope):
        with self.database.transaction() as run:
            row = self._row(run, operation_id, for_update=True)
            now = now_utc()
            if self._admission(run, operation_id).get("ssm_scope") != ssm_scope:
                raise OperationError(409, "ssm_scope_changed")
            if (row["claim_action"] not in ("deploy", "reconcile_deploy")
                    or report["attempt_id"] != row["attempt_id"]
                    or report["claim_version"] != int(row["claim_version"])
                    or now >= timestamp(row["next_check_at"])
                    or now >= timestamp(row["created_at"]) + SSM_RUN_TIMEOUT):
                raise OperationError(409, "stale_claim")
            if report["observed_digest"] != row["digest"]:
                raise OperationError(409, "deployed_digest_mismatch")
            if row["status"] == "cancelling":
                self._finish_cancellation(run, row, report["revision"], observed_at=now)
                return
            if report["gate_outcome"] == "failed":
                run("""
                    UPDATE beacon_local.operations SET status = 'baking', hold_reason = $3,
                        last_observed_at = $4, next_check_at = $4, provider_action_id = $5,
                        claim_action = NULL, claim_approval_id = NULL
                    WHERE project = $1 AND operation_id = $2
                    """, self.project, operation_id, SSM_FAILED, now, report["revision"])
                self._event(run, operation_id, SSM_FAILED, **report)
                return
            run("""
                UPDATE beacon_local.operations SET status = 'completed', hold_reason = NULL,
                    last_observed_at = $3, next_check_at = NULL, provider_action_id = $4,
                    claim_action = NULL, claim_approval_id = NULL
                WHERE project = $1 AND operation_id = $2
                """, self.project, operation_id, now, report["revision"])
            self._event(run, operation_id, "ssm_gate_passed", **report)
            self._event(run, operation_id, "completed", digest=row["digest"], attempt_id=row["attempt_id"])

    def report(self, operation_id, report):
        with self.database.transaction() as run:
            row = self._row(run, operation_id, for_update=True)
            if self._admission(run, operation_id).get("ssm_scope") is not None:
                raise OperationError(409, "ssm_report_required")
            now = now_utc()
            action = row["claim_action"]
            if (not action or report["attempt_id"] != row["attempt_id"]
                    or report["claim_version"] != int(row["claim_version"])
                    or now >= timestamp(row["next_check_at"])):
                raise OperationError(409, "stale_claim")

            provider_action_id = report["provider_action_id"]
            observation = report["observed_digest"]
            if row["provider_action_id"] and row["provider_action_id"] != provider_action_id:
                raise OperationError(409, "provider_action_mismatch")
            if action in ("deploy", "reconcile_deploy") and observation != row["digest"]:
                raise OperationError(409, "deployed_digest_mismatch")

            if action in ("deploy", "reconcile_deploy"):
                self._event(run, operation_id, "deployed", digest=observation,
                            provider_action_id=provider_action_id, attempt_id=row["attempt_id"])
            if row["status"] == "cancelling":
                self._finish_cancellation(run, row, provider_action_id, observed_at=now)
                return

            status, reason, start = self._observe(run, operation_id, row, now, observation, report["healthy"])
            if action == "verify_approval" and row["status"] == "awaiting_approval":
                status, reason = self._approval_result(run, operation_id, row, report, status, reason)

            next_check = None if status == "completed" else now + self.poll_interval
            run("""
                UPDATE beacon_local.operations SET status = $3, hold_reason = $4, healthy_since = $5,
                    last_observed_at = $6, next_check_at = $7, provider_action_id = $8,
                    claim_action = NULL, claim_approval_id = NULL
                WHERE project = $1 AND operation_id = $2
                """, self.project, operation_id, status, reason, start, now, next_check, provider_action_id)
            self._event(run, operation_id, "observed", healthy=report["healthy"], status=status, hold_reason=reason,
                        digest=observation, attempt_id=row["attempt_id"], provider_action_id=provider_action_id)

    def _observe(self, run, operation_id, row, now, observation, healthy):
        last = timestamp(row["last_observed_at"])
        healthy_since = timestamp(row["healthy_since"])
        if not healthy or observation != row["digest"]:
            return "baking", "unhealthy", None
        if last and now - last > self.max_gap:
            self._event(run, operation_id, "health_gap", attempt_id=row["attempt_id"], last_observed_at=last.isoformat())
            return "baking", "health_gap", now
        if healthy_since is None:
            return "baking", row["hold_reason"] or "bake_pending", now
        if now - healthy_since < self.bake_interval:
            return "baking", row["hold_reason"] or "bake_pending", healthy_since
        if row["status"] == "awaiting_approval":
            return "awaiting_approval", row["hold_reason"], healthy_since
        self._event(run, operation_id, "bake_completed", attempt_id=row["attempt_id"])
        return "awaiting_approval", "approval_required", healthy_since

    def _approval_result(self, run, operation_id, row, report, status, reason):
        verdict = report.get("approval_result")
        if verdict not in ("valid", "invalid", "wrong_attempt"):
            raise OperationError(400, "approval_result_required")
        if status != "awaiting_approval":
            return status, reason
        approval_id = int(row["claim_approval_id"])
        run("""
            UPDATE beacon_local.approvals SET verification = $1
            WHERE project = $2 AND operation_id = $3 AND id = $4
            """, verdict, self.project, operation_id, approval_id)
        self._event(run, operation_id, "approval_verified", verdict=verdict, approval_id=approval_id,
                    attempt_id=row["attempt_id"])
        if verdict == "valid":
            self._event(run, operation_id, "completed", approval_id=approval_id, attempt_id=row["attempt_id"],
                        provider_action_id=row["provider_action_id"], digest=row["digest"])
            return "completed", None
        return "awaiting_approval", "invalid_approval" if verdict == "invalid" else "wrong_attempt"
