"""Schedule a single approved successor without reopening the Development operation."""

import base64
import json
import logging
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from uuid import UUID, uuid5

from local_api import DIGEST, matches
from local_operations import OperationError
from private_ssm import QUALIFIED_LAMBDA


LOG = logging.getLogger(__name__)
EVENT = "promotion_execution_state"
POLL = timedelta(seconds=15)
LEASE = timedelta(seconds=75)


def uuid(value):
    try:
        return isinstance(value, str) and str(UUID(value)) == value
    except ValueError:
        return False


def utc(value):
    if not isinstance(value, str) or not value.endswith("Z"):
        raise ValueError("Approval timestamps must be UTC")
    return datetime.fromisoformat(value[:-1] + "+00:00")


@dataclass(frozen=True)
class Route:
    approval: dict
    envelope: dict
    worker_arn: str
    worker_role_id: str

    @property
    def operation(self):
        return self.approval["operation_id"]


def load_routes(serialized, grants, held, region):
    config = json.loads(serialized)
    if not isinstance(config, dict):
        raise ValueError("BEACON_PROMOTION_EXECUTIONS must be keyed by project")
    indexed = {(binding["project"], binding["operation_id"]): binding for binding in held}
    routes = {}
    fields = {"project", "operation_id", "approval_id", "digest", "held_policy_digest", "execution_binding_digest",
              "approved_at", "execute_before", "recover_before"}
    evidence_fields = {"policy_evidence_digest", "strength_evidence_digest"}
    for project, value in config.items():
        if not isinstance(value, dict) or set(value) != {"worker_arn", "payload", "signature"}:
            raise ValueError("Promotion execution requires a numbered Worker and signed approval")
        worker = value["worker_arn"]
        roles = [role for role, grant in grants.get(project, {}).items() if grant == ["worker"]]
        if (not matches(QUALIFIED_LAMBDA, worker) or QUALIFIED_LAMBDA.fullmatch(worker)[1] != region
                or len(roles) != 1 or any(item.worker_arn == worker for item in routes.values())):
            raise ValueError("Promotion execution requires a dedicated regional Worker version")
        payload = base64.b64decode(value["payload"], validate=True)
        signature = base64.b64decode(value["signature"], validate=True)
        approval = json.loads(payload)
        if not isinstance(approval, dict) or len(payload) > 1800 or len(signature) != 64:
            raise ValueError("Invalid signed promotion approval fields")
        evidence = set(approval) & evidence_fields
        if len(evidence) != 1 or set(approval) != fields | evidence:
            raise ValueError("Invalid signed promotion approval fields")
        evidence_field = evidence.pop()
        if (approval["project"] != project or not uuid(approval["operation_id"]) or not uuid(approval["approval_id"])
                or not all(matches(DIGEST, approval[key]) for key in (
                    "digest", "held_policy_digest", "execution_binding_digest", evidence_field,
                ))):
            raise ValueError("Approval requires an exact operation, digest, policy, and its evidence")
        binding = indexed.get((project, approval["operation_id"]))
        if not binding or (approval["digest"], approval["held_policy_digest"]) != (binding["digest"], binding["policy_digest"]):
            raise ValueError("Approval differs from the enrolled successor")
        begins, ends, recovery = (utc(approval[key]) for key in ("approved_at", "execute_before", "recover_before"))
        if not begins < ends < recovery or recovery - begins > timedelta(hours=24):
            raise ValueError("Approval must bound forward and recovery time within 24 hours")
        routes[project] = Route(approval, {key: value[key] for key in ("payload", "signature")}, worker, roles[0])
    return routes


class Promotion:
    def __init__(self, operations, route, now=None):
        self.ops = operations
        self.route = route
        self.now = now or (lambda: datetime.now(timezone.utc))

    def read(self, run):
        result = run("""SELECT detail FROM beacon_local.events WHERE project = $1 AND operation_id = $2
                      AND type = $3 ORDER BY sequence DESC LIMIT 1""", self.ops.project, self.route.operation, EVENT)
        return json.loads(result[0]["detail"]) if result else None

    def write(self, run, state):
        self.ops._event(run, self.route.operation, EVENT, **state)

    def enroll(self, run):
        # Serialize across different original operations within this project.
        run("SELECT pg_advisory_xact_lock(hashtext($1), hashtext('jaws-private-ssm'))", self.ops.project)
        self.ops._row(run, self.route.operation, for_update=True)
        existing = self.read(run)
        if existing:
            if existing["envelope"] != self.route.envelope:
                raise OperationError(409, "promotion_approval_changed")
            return
        if run("""SELECT 1 FROM (
                     SELECT DISTINCT ON (operation_id) detail FROM beacon_local.events
                     WHERE project = $1 AND type = $2 ORDER BY operation_id, sequence DESC
                   ) AS latest WHERE latest.detail->>'state' NOT IN ('promoted','recovered')""",
               self.ops.project, EVENT):
            raise OperationError(409, "another_project_promotion_must_be_reconciled")
        if run("""SELECT 1 FROM beacon_local.operations AS operation
                   WHERE operation.project = $1 AND operation.next_check_at IS NOT NULL
                     AND EXISTS (SELECT 1 FROM beacon_local.events AS event
                                 WHERE event.project = operation.project AND event.operation_id = operation.operation_id
                                   AND event.type = 'admitted' AND event.detail ? 'ssm_scope')""", self.ops.project):
            raise OperationError(409, "development_execution_must_be_reconciled")
        now = self.now()
        if not utc(self.route.approval["approved_at"]) <= now < utc(self.route.approval["execute_before"]):
            raise OperationError(409, "promotion_approval_window_closed")
        self.write(run, {"envelope": self.route.envelope, "state": "active", "phase": "forward", "version": 0,
                         "execution_id": "", "forward_execution_id": "", "due_at": now.isoformat(), "outcome": "approved"})

    def due(self):
        with self.ops.database.transaction(read_only=True) as run:
            state = self.read(run)
        return self.is_due(state)

    def is_due(self, state):
        return bool(state and state["envelope"] == self.route.envelope and state["state"] == "active"
                    and datetime.fromisoformat(state["due_at"]) <= self.now())

    def claim(self):
        with self.ops.database.transaction() as run:
            self.ops._row(run, self.route.operation, for_update=True)
            state = self.read(run)
            if not self.is_due(state):
                return None
            now = self.now()
            if now >= utc(self.route.approval["recover_before"]) + LEASE:
                state.update(state="held", due_at=None, outcome="approval_window_closed")
                self.write(run, state)
                return None
            state.update(version=state["version"] + 1, due_at=(now + LEASE).isoformat(), outcome="claimed")
            self.write(run, state)
            token = uuid5(UUID(self.route.approval["approval_id"]), state["phase"])
            return {key: state[key] for key in ("phase", "version", "execution_id", "forward_execution_id", "envelope")} | {
                "client_token": str(token),
            }

    def report(self, body):
        with self.ops.database.transaction() as run:
            self.ops._row(run, self.route.operation, for_update=True)
            state = self.read(run)
            if not state or state["state"] != "active" or state["envelope"] != self.route.envelope:
                raise OperationError(409, "promotion_not_active")
            if (body["version"] != state["version"] or body["phase"] != state["phase"]
                    or body["approval_id"] != self.route.approval["approval_id"] or state["outcome"] != "claimed"
                    or self.now() >= datetime.fromisoformat(state["due_at"])):
                raise OperationError(409, "stale_promotion_claim")
            execution = body["execution_id"]
            if state["execution_id"] and state["execution_id"] != execution:
                raise OperationError(409, "promotion_execution_changed")
            state.update(execution_id=execution, outcome=body["outcome"], evidence_digest=body["evidence_digest"])
            if body["outcome"] == "passed":
                state.update(state="promoted" if state["phase"] == "forward" else "recovered", due_at=None)
            elif body["outcome"] == "failed" and state["phase"] == "forward":
                state.update(phase="recovery", forward_execution_id=execution, execution_id="", due_at=self.now().isoformat())
            elif body["outcome"] in ("failed", "hold"):
                state.update(state="held", due_at=None)
            else:
                state["due_at"] = (self.now() + POLL).isoformat()
            self.write(run, state)


def valid_report(body):
    keys = {"promotion", "phase", "version", "approval_id", "execution_id", "outcome", "evidence_digest"}
    if (set(body) != keys or body["promotion"] is not True or body["phase"] not in ("forward", "recovery")
            or type(body["version"]) is not int or body["version"] <= 0 or not uuid(body["approval_id"])):
        return False
    outcome, execution, evidence = body["outcome"], body["execution_id"], body["evidence_digest"]
    if outcome == "hold":
        return (execution == "" or uuid(execution)) and evidence == ""
    return uuid(execution) and ((outcome == "passed" and matches(DIGEST, evidence))
                                or (outcome in ("running", "failed") and evidence == ""))
