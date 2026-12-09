"""One approved synchronous Worker wake on the paused private API."""

import base64
import binascii
import hashlib
import json
import re
import secrets
from datetime import datetime, timezone

from local_api import LABEL
from local_operations import OperationError

UUID = re.compile(r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}")
HEX = re.compile(r"[a-f0-9]{64}")
ROUTE = re.compile(
    r"/v1/projects/(?P<project>[A-Za-z0-9][A-Za-z0-9_.-]{0,127})/operations/"
    r"(?P<operation_id>[a-f0-9-]{36})/canary/(?P<action>wake|claim|report)"
)
LAMBDA_ARN = r"arn:aws:lambda:{region}:{account}:function:[A-Za-z0-9_-]{{1,64}}"
SIGN_ALGORITHM = "RSASSA_PKCS1_V1_5_SHA_256"
GRANT_FIELDS = {
    "run_id", "project", "request_id", "operation_id", "attempt_id", "worker_arn", "function_arn",
    "alias", "predecessor_version", "predecessor_revision", "candidate_version", "candidate_sha256",
    "issued_at", "expires_at",
}


def sha256(value):
    return hashlib.sha256(value.encode()).hexdigest()


def epoch():
    return int(datetime.now(timezone.utc).timestamp())


def config_from_env(env):
    raw = env.get("BEACON_CANARY_CONFIG")
    if not raw:
        return None
    config = json.loads(raw)
    fields = {"project", "request_id", "run_id", "worker_arn", "function_arn", "alias", "issuer_key_arn", "fence_bucket"}
    account, region = env.get("BEACON_ACCOUNT", ""), env.get("AWS_REGION", env.get("AWS_DEFAULT_REGION", ""))
    if not (isinstance(config, dict) and set(config) == fields
            and all(isinstance(value, str) for value in config.values())
            and re.fullmatch(r"[0-9]{12}", account) and re.fullmatch(r"[a-z0-9-]+", region)):
        raise ValueError("Invalid Beacon canary configuration")
    function = LAMBDA_ARN.format(region=region, account=account)
    key = rf"arn:aws:kms:{region}:{account}:key/[a-f0-9-]{{36}}"
    if (not all(LABEL.fullmatch(config[name]) for name in ("project", "request_id", "run_id"))
            or not re.fullmatch(function + r":[1-9][0-9]*", config["worker_arn"])
            or not re.fullmatch(function, config["function_arn"])
            or config["function_arn"] == config["worker_arn"].rsplit(":", 1)[0]
            or not re.fullmatch(r"[A-Za-z][A-Za-z0-9_-]{0,127}", config["alias"])
            or not re.fullmatch(key, config["issuer_key_arn"])
            or not re.fullmatch(r"[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]", config["fence_bucket"])):
        raise ValueError("Canary requires regional immutable Worker, isolated target, issuer key and fence bucket")
    return config | {"account": account, "region": region}


class Canary:
    def __init__(self, config, operations, verify, consume, invoke):
        self.config = config
        self.operations = operations
        self.verify = verify
        self.consume = consume
        self.invoke = invoke

    def authorize(self, operation_id, envelope):
        try:
            if set(envelope) != {"payload", "signature"}:
                raise ValueError
            payload = envelope["payload"]
            signature = base64.b64decode(envelope["signature"], validate=True)
            grant = json.loads(payload)
            if (not isinstance(grant, dict) or set(grant) != GRANT_FIELDS
                    or not payload.isascii() or len(payload) > 4096
                    or json.dumps(grant, sort_keys=True, separators=(",", ":")) != payload
                    or not all(isinstance(grant[key], str) for key in GRANT_FIELDS - {"issued_at", "expires_at"})
                    or not all(type(grant[key]) is int for key in ("issued_at", "expires_at"))
                    or not grant["issued_at"] <= epoch() < grant["expires_at"] <= grant["issued_at"] + 900
                    or not all(grant[key] == self.config[key] for key in (
                        "run_id", "project", "request_id", "worker_arn", "function_arn", "alias"))
                    or grant["operation_id"] != operation_id or not UUID.fullmatch(operation_id)
                    or not UUID.fullmatch(grant["attempt_id"]) or not HEX.fullmatch(grant["candidate_sha256"])
                    or not all(re.fullmatch(r"[1-9][0-9]{0,15}", grant[name])
                               for name in ("predecessor_version", "candidate_version"))
                    or grant["candidate_version"] == grant["predecessor_version"]
                    or not re.fullmatch(r"[A-Za-z0-9_-]{1,128}", grant["predecessor_revision"])
                    or not 256 <= len(signature) <= 512):
                raise ValueError
        except (ValueError, TypeError, AttributeError, binascii.Error) as error:
            raise OperationError(400, "invalid_canary_grant") from error
        if not self.verify(payload.encode(), signature):
            raise OperationError(403, "invalid_canary_signature")
        return grant

    def wake(self, operation_id, envelope, actor):
        grant = self.authorize(operation_id, envelope)
        ops = self.operations
        token = secrets.token_hex(32)
        marker = {"grant_sha256": sha256(envelope["payload"]), "token_sha256": sha256(token)}
        with ops.database.transaction() as run:
            row = ops._row(run, operation_id, for_update=True)
            if (row["status"] != "admitted" or row["request_id"] != grant["request_id"]
                    or row["attempt_id"] != grant["attempt_id"] or row["digest"] != "sha256:" + grant["candidate_sha256"]):
                raise OperationError(409, "canary_admission_mismatch")
            if run("""SELECT 1 FROM beacon_local.operations WHERE project = $1 AND operation_id <> $2
                      AND status NOT IN ('completed','cancelled') LIMIT 1""", ops.project, operation_id):
                raise OperationError(409, "canary_other_operation_pending")
            if epoch() >= grant["expires_at"]:
                raise OperationError(409, "canary_expired")
            self.consume("wake", marker)
            run("""UPDATE beacon_local.operations SET status = 'deploying', hold_reason = 'canary_reconciliation_required',
                   next_check_at = '9999-01-01T00:00:00Z' WHERE project = $1 AND operation_id = $2""",
                ops.project, operation_id)
            ops._event(run, operation_id, "canary_wake_reserved", **marker, actor=actor,
                       attempt_id=grant["attempt_id"], envelope=envelope)
        # The spend is permanent even if the process stops before a response is available.
        if epoch() >= grant["expires_at"]:
            raise OperationError(409, "canary_expired")
        self.invoke({"project": ops.project, "operation_id": operation_id, "attempt_id": grant["attempt_id"], "token": token})

    def reserved(self, run, operation_id, token, status):
        ops = self.operations
        row = ops._row(run, operation_id, for_update=True)
        if row["status"] != status or not isinstance(token, str) or not HEX.fullmatch(token):
            raise OperationError(409, "canary_unavailable")
        events = run("""SELECT detail FROM beacon_local.events
                        WHERE project = $1 AND operation_id = $2 AND type = 'canary_wake_reserved' LIMIT 2""",
                     ops.project, operation_id)
        if len(events) != 1:
            raise OperationError(409, "canary_unavailable")
        reservation = json.loads(events[0]["detail"])
        if not secrets.compare_digest(reservation["token_sha256"], sha256(token)):
            raise OperationError(409, "canary_unavailable")
        envelope = reservation["envelope"]
        grant = json.loads(envelope["payload"])
        if (grant["run_id"] != self.config["run_id"] or grant["request_id"] != row["request_id"]
                or grant["attempt_id"] != row["attempt_id"]):
            raise OperationError(409, "canary_unavailable")
        if epoch() >= grant["expires_at"]:
            raise OperationError(409, "canary_expired")
        return envelope, grant

    def claim(self, operation_id, body, actor):
        if set(body) != {"token"}:
            raise OperationError(400, "invalid_canary_claim")
        ops = self.operations
        with ops.database.transaction() as run:
            envelope, grant = self.reserved(run, operation_id, body["token"], "deploying")
            if run("""SELECT 1 FROM beacon_local.events WHERE project = $1 AND operation_id = $2
                      AND type = 'canary_claimed'""", ops.project, operation_id):
                raise OperationError(409, "canary_claim_spent")
            self.consume("claim", {"grant_sha256": sha256(envelope["payload"])})
            ops._event(run, operation_id, "canary_claimed", actor=actor, attempt_id=grant["attempt_id"])
            return envelope

    def report(self, operation_id, body, actor):
        fields = {"token", "provider_revision", "worker_request_id", "provider_request_id"}
        if set(body) != fields or any(not isinstance(body[key], str) or not re.fullmatch(
                r"[A-Za-z0-9_-]{1,128}", body[key]) for key in fields):
            raise OperationError(400, "invalid_canary_report")
        ops = self.operations
        with ops.database.transaction() as run:
            _, grant = self.reserved(run, operation_id, body["token"], "deploying")
            if not run("""SELECT 1 FROM beacon_local.events WHERE project = $1 AND operation_id = $2
                          AND type = 'canary_claimed' AND detail ->> 'actor' = $3""", ops.project, operation_id, actor):
                raise OperationError(409, "canary_unclaimed")
            if grant["predecessor_revision"] == body["provider_revision"]:
                raise OperationError(409, "canary_revision_unchanged")
            run("""UPDATE beacon_local.operations SET status = 'completed', hold_reason = NULL,
                   next_check_at = NULL, provider_action_id = $3
                   WHERE project = $1 AND operation_id = $2""", ops.project, operation_id, body["provider_revision"])
            ops._event(run, operation_id, "canary_completed", attempt_id=grant["attempt_id"], actor=actor,
                       **{key: body[key] for key in fields - {"token"}})


def aws_canary(config, operations):
    import boto3
    from botocore.config import Config
    from botocore.exceptions import BotoCoreError, ClientError

    session = boto3.Session(region_name=config["region"])
    once = Config(ignore_configured_endpoint_urls=True, retries={"total_max_attempts": 1}, connect_timeout=2, read_timeout=4)
    kms = session.client("kms", config=once)
    s3 = session.client("s3", config=once)
    worker = session.client("lambda", config=once.merge(Config(read_timeout=17)))

    def verify(payload, signature):
        try:
            result = kms.verify(KeyId=config["issuer_key_arn"], Message=payload, MessageType="RAW",
                                Signature=signature, SigningAlgorithm=SIGN_ALGORITHM)
            return result["SignatureValid"] and result["KeyId"] == config["issuer_key_arn"]
        except kms.exceptions.KMSInvalidSignatureException:
            return False
        except (BotoCoreError, ClientError) as error:
            raise OperationError(503, "canary_issuer_unavailable") from error

    def consume(step, document):
        try:
            s3.put_object(Bucket=config["fence_bucket"], ExpectedBucketOwner=config["account"],
                          Key=f"beacon-canary/{config['run_id']}/{step}.json",
                          Body=json.dumps(document, sort_keys=True).encode(), IfNoneMatch="*",
                          ContentType="application/json")
        except ClientError as error:
            if error.response.get("ResponseMetadata", {}).get("HTTPStatusCode") in (409, 412):
                raise OperationError(409, "canary_authority_spent") from error
            raise OperationError(503, "canary_fence_unavailable") from error
        except BotoCoreError as error:
            raise OperationError(503, "canary_fence_unavailable") from error

    def invoke(event):
        try:
            result = worker.invoke(FunctionName=config["worker_arn"], InvocationType="RequestResponse",
                                   Payload=json.dumps(event).encode())
            with result["Payload"] as stream:
                body = stream.read(4097)
            if len(body) > 4096 or result["StatusCode"] != 200 or result.get("FunctionError"):
                raise OperationError(503, "canary_reconciliation_required")
            reply = json.loads(body)
            if not isinstance(reply, dict) or reply.get("operation_id") != event["operation_id"] or reply.get("status") != "canary_completed":
                raise OperationError(503, "canary_reconciliation_required")
        except (BotoCoreError, ClientError, ValueError) as error:
            raise OperationError(503, "canary_reconciliation_required") from error

    return Canary(config, operations, verify, consume, invoke)
