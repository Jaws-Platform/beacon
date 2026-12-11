"""Private, single-target CI qualification using the enrolled project Worker."""

import json
import logging
import re
from dataclasses import dataclass

from local_api import DIGEST, LABEL, UUID, matches


LOG = logging.getLogger("beacon.private_ssm")
QUALIFIED_LAMBDA = re.compile(r"arn:aws:lambda:([a-z0-9-]+):[0-9]{12}:function:[A-Za-z0-9_-]{1,64}:[1-9][0-9]{0,15}")


@dataclass(frozen=True)
class SSMRoute:
    deployment: str
    revision: str
    repository: str
    binding_digest: str
    worker_arn: str
    worker_role_id: str

    def accepts(self, publication):
        return bool(publication and publication["deployment"] == self.deployment
                    and publication["policy_revision"] == self.revision
                    and publication["source_repository"] == self.repository)

    def scope(self):
        return {"deployment": self.deployment, "policy_revision": self.revision,
                "source_repository": self.repository, "binding_digest": self.binding_digest,
                "worker_arn": self.worker_arn, "worker_role_id": self.worker_role_id}


def load_routes(serialized, grants, publishers, region):
    raw = json.loads(serialized)
    if not isinstance(raw, dict):
        raise ValueError("BEACON_SSM_ROUTES must be keyed by project")
    routes = {}
    for project, route in raw.items():
        if not isinstance(route, dict) or set(route) != {"deployment", "binding_digest", "worker_arn"}:
            raise ValueError("Invalid private SSM route")
        deployment, digest, worker = (route[key] for key in ("deployment", "binding_digest", "worker_arn"))
        if not (matches(LABEL, deployment) and matches(DIGEST, digest) and matches(QUALIFIED_LAMBDA, worker)
                and QUALIFIED_LAMBDA.fullmatch(worker)[1] == region):
            raise ValueError("SSM routes require a deployment, binding digest and regional Worker version ARN")
        publisher = publishers.get(project, {}).get(deployment)
        workers = [role for role, access in grants.get(project, {}).items() if access == ["worker"]]
        if publisher is None or len(workers) != 1 or any(item.worker_arn == worker for item in routes.values()):
            raise ValueError("SSM routes require one enrolled publisher and a dedicated Worker role and version")
        routes[project] = SSMRoute(deployment, publisher["policy_revision"], publisher["source_repository"],
                                   digest, worker, workers[0])
    return routes


def valid_report(body):
    fields = {"attempt_id", "claim_version", "observed_digest", "revision",
              "gate_command_id", "gate_evidence_digest", "gate_outcome"}
    outcome = body.get("gate_outcome")
    verdict = ((outcome == "passed" and set(body) == fields) or
               (outcome == "failed" and set(body) == fields | {"gate_failure"}
                and body["gate_failure"] in ("command_failed", "invalid_evidence")))
    return (verdict
            and matches(re.compile(UUID), body["attempt_id"])
            and type(body["claim_version"]) is int and body["claim_version"] > 0
            and matches(DIGEST, body["observed_digest"])
            and matches(LABEL, body["revision"])
            and matches(re.compile(UUID), body["gate_command_id"])
            and matches(DIGEST, body["gate_evidence_digest"]))


def wake_due(operations, routes, stop, promotions=None):
    import boto3
    from botocore.config import Config
    from botocore.exceptions import BotoCoreError, ClientError
    from local_postgres import DatabaseError

    client = boto3.client("lambda", config=Config(ignore_configured_endpoint_urls=True,
                                                 retries={"total_max_attempts": 1},
                                                 connect_timeout=2, read_timeout=4))
    while not stop.is_set():
        for project, route in routes.items():
            if stop.is_set():
                return
            try:
                for operation in operations[project].due(ssm_scope=route.scope()):
                    wake = json.dumps({"project": project, "operation_id": operation}).encode()
                    result = client.invoke(FunctionName=route.worker_arn, InvocationType="Event", Payload=wake)
                    if result["StatusCode"] != 202:
                        LOG.warning("Worker rejected wake project=%s operation=%s", project, operation)
            except (BotoCoreError, ClientError, DatabaseError):
                LOG.warning("Private SSM wake unavailable project=%s", project)
        for project, promotion in (promotions or {}).items():
            if stop.is_set():
                return
            try:
                if promotion.due():
                    wake = json.dumps({"project": project, "operation_id": promotion.route.operation}).encode()
                    result = client.invoke(FunctionName=promotion.route.worker_arn, InvocationType="Event", Payload=wake)
                    if result["StatusCode"] != 202:
                        LOG.warning("Worker rejected promotion wake project=%s", project)
            except (BotoCoreError, ClientError, DatabaseError):
                LOG.warning("Private promotion wake unavailable project=%s", project)
        stop.wait(5)
