"""Serve the paused PostgreSQL API through the mutually authenticated Tooling proxy."""

import hashlib
import hmac
import json
import re
import signal
import ssl
import threading
from http.server import ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace

from local_api import DIGEST, Handler, LABEL, OPERATION_PATH, database_dsn, matches, required
from local_operations import OperationError, Operations
from local_postgres import Postgres
from local_schema_version import check_startup
from private_canary import ROUTE as CANARY_ROUTE, UUID, aws_canary, config_from_env
from private_promotion import Promotion, load_routes as load_promotion_routes, valid_report as valid_promotion_report
from private_ssm import load_routes, valid_report as valid_ssm_report, wake_due as wake_ssm_due


ROLE_ID = re.compile(r"AROA[A-Z0-9]{12,28}")
ECR_SOURCE = re.compile(r"(?P<account>[0-9]{12})\.dkr\.ecr\.[a-z0-9-]+\.amazonaws\.com/[a-z0-9]+(?:[._/-][a-z0-9]+)*")
SESSION_ID = re.compile(r"(AROA[A-Z0-9]{12,28}):[A-Za-z0-9_+=,.@-]{2,64}")
READ_ROLES = frozenset({"reader", "submitter", "canceller", "issuer", "worker"})


def load_grants(serialized):
    grants = json.loads(serialized)
    if not isinstance(grants, dict) or not grants:
        raise ValueError("BEACON_PROJECT_GRANTS requires at least one project")
    for project, bindings in grants.items():
        if not LABEL.fullmatch(project) or not isinstance(bindings, dict) or not bindings:
            raise ValueError("Invalid Beacon project or empty bindings")
        for principal, roles in bindings.items():
            if not ROLE_ID.fullmatch(principal) or not isinstance(roles, list) or not roles or any(
                not isinstance(role, str) or role not in READ_ROLES | {"canary_operator", "publisher"} for role in roles
            ):
                raise ValueError("Beacon grants require IAM role IDs and known API roles")
            if any(role in roles and roles != [role] for role in ("worker", "publisher")):
                raise ValueError("An API Worker or CI publisher cannot hold another API role")
    worker_ids = [principal for bindings in grants.values() for principal, roles in bindings.items()
                  if roles in (["worker"], ["canary_operator"], ["publisher"])]
    configured_ids = [principal for bindings in grants.values() for principal in bindings]
    if any(configured_ids.count(principal) != 1 for principal in worker_ids):
        raise ValueError("Each Worker, canary operator, or CI publisher must be dedicated to one project")
    return grants


def load_ci_publishers(serialized, grants):
    configured = json.loads(serialized)
    if not isinstance(configured, dict):
        raise ValueError("BEACON_CI_PUBLISHERS must be keyed by project and deployment")
    for project, routes in configured.items():
        if project not in grants or not isinstance(routes, dict) or not routes:
            raise ValueError("CI publishers require a granted project and at least one deployment")
        for deployment, route in routes.items():
            if not LABEL.fullmatch(deployment) or not isinstance(route, dict) or set(route) != {
                "publisher_role_id", "source_repository", "policy_revision",
            }:
                raise ValueError("Invalid CI publisher binding")
            role, source, revision = (route[key] for key in ("publisher_role_id", "source_repository", "policy_revision"))
            if (not matches(ROLE_ID, role) or grants[project].get(role) != ["publisher"]
                    or not matches(ECR_SOURCE, source) or len(source) > 350 or not matches(LABEL, revision)):
                raise ValueError("CI publisher requires a dedicated role, exact ECR repository and current policy revision")
    return configured



def load_held_promotions(serialized, grants):
    bindings = json.loads(serialized)
    if not isinstance(bindings, list):
        raise ValueError("BEACON_HELD_PROMOTIONS must be an array of protected stage bindings")
    keys = set()
    for binding in bindings:
        if not isinstance(binding, dict) or set(binding) != {
            "project", "operation_id", "digest", "deployment", "policy_revision", "policy_digest",
            "development", "target",
        }:
            raise ValueError("Invalid held promotion binding fields")
        development, target = binding["development"], binding["target"]
        if not isinstance(development, dict) or set(development) != {
            "attempt_id", "policy_revision", "source_repository", "build_evidence_digest", "gate_evidence_digest",
        } or not isinstance(target, dict) or set(target) != {
            "account_id", "region", "instance_id", "repository",
        }:
            raise ValueError("Held promotion requires the exact Development evidence and Production target")
        project, operation = binding["project"], binding["operation_id"]
        if (not matches(LABEL, project) or project not in grants or not matches(UUID, operation)
                or not matches(UUID, development["attempt_id"])
                or not all(matches(LABEL, value) for value in (
                    binding["deployment"], binding["policy_revision"], development["policy_revision"],
                ))
                or not all(matches(DIGEST, value) for value in (
                    binding["digest"], binding["policy_digest"], development["build_evidence_digest"],
                    development["gate_evidence_digest"],
                ))):
            raise ValueError("Held promotion requires an enrolled project, exact operation, digest and evidence")
        source = (ECR_SOURCE.fullmatch(development["source_repository"])
                  if isinstance(development["source_repository"], str) else None)
        if (not source or not matches(ECR_SOURCE, target["repository"])
                or not matches(re.compile(r"[0-9]{12}"), target["account_id"])
                or not matches(re.compile(r"[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+"), target["region"])
                or not matches(re.compile(r"i-(?:[a-f0-9]{8}|[a-f0-9]{17})"), target["instance_id"])
                or not target["repository"].startswith(
                    f'{target["account_id"]}.dkr.ecr.{target["region"]}.amazonaws.com/'
                )
                or target["account_id"] == source["account"]):
            raise ValueError("Held promotion requires an exact Production repository and a distinct workload account")
        key = project, operation
        if key in keys:
            raise ValueError("Only one held Production binding may be supplied per operation")
        keys.add(key)
    return sorted(bindings, key=lambda entry: (entry["project"], entry["operation_id"]))

class PrivateHandler(Handler):
    def dispatch(self):
        peer = self.connection.getpeercert(binary_form=True)
        if not peer or not hmac.compare_digest(hashlib.sha256(peer).hexdigest(), self.server.proxy_fingerprint):
            self.respond(403, {"error": "untrusted_proxy"})
            return
        super().dispatch()

    def route(self):
        match = CANARY_ROUTE.fullmatch(self.path) if self.command == "POST" else None
        canary = getattr(self.server, "canary", None)
        if not match or not canary:
            return self.route_ssm()
        project, operation_id, action = match.group("project", "operation_id", "action")
        if project != canary.config["project"] or not UUID.fullmatch(operation_id):
            raise OperationError(404, "route_not_found")
        actor = self.require_role(project, "canary_operator" if action == "wake" else "worker")
        body = self.read_body()
        if action == "wake":
            canary.wake(operation_id, body, actor)
            self.respond(202, {"status": "canary_wake_observed"})
        elif action == "claim":
            self.respond(200, canary.claim(operation_id, body, actor))
        else:
            canary.report(operation_id, body, actor)
            self.respond(204)

    def route_ssm(self):
        match = OPERATION_PATH.fullmatch(self.path) if self.command == "POST" else None
        if not match or match["action"] not in ("claim", "report"):
            return super().route()
        project, operation_id, action = match["project"], match["id"], match["action"]
        route = getattr(self.server, "ssm_routes", {}).get(project)
        promotion = getattr(self.server, "promotions", {}).get(project)
        if not (route or promotion) or not UUID.fullmatch(operation_id):
            return super().route()
        role = self.require_role(project, "worker").split(":", 1)[0]
        operations = self.operations_for(project)
        body = self.read_body()
        if "promotion" in body:
            if not promotion or promotion.route.operation != operation_id:
                raise OperationError(404, "promotion_not_enrolled")
            if role != promotion.route.worker_role_id:
                raise OperationError(403, "forbidden")
            if action == "claim" and set(body) == {"promotion"} and body["promotion"] is True:
                claim = promotion.claim()
                self.respond(200 if claim else 204, claim)
            elif action == "report" and valid_promotion_report(body):
                promotion.report(body)
                self.respond(204)
            else:
                raise OperationError(400, "invalid_promotion_message")
            return
        if not route or role != route.worker_role_id:
            raise OperationError(403, "forbidden")
        if action == "claim":
            if body:
                raise OperationError(400, "invalid_claim")
            claim = operations.claim(operation_id, ssm_scope=route.scope())
            self.respond(200 if claim else 204, claim)
        elif valid_ssm_report(body):
            operations.report_ssm(operation_id, body, route.scope())
            self.respond(204)
        else:
            raise OperationError(400, "invalid_ssm_report")

    def submit_request(self, project, operations):
        routes = getattr(self.server, "ci_publishers", {}).get(project)
        if not routes:
            return super().submit_request(project, operations)
        actor = self.require_role(project, "publisher")
        body = self.read_body()
        if (set(body) != {"request_id", "digest", "publication"} or not matches(LABEL, body["request_id"])
                or not matches(DIGEST, body["digest"]) or not isinstance(body["publication"], dict)):
            raise OperationError(400, "invalid_image_publication")
        publication = body["publication"]
        fields = {"source_repository", "deployment", "policy_revision"}
        if (set(publication) not in (fields, fields | {"evidence_digest"})
                or not matches(LABEL, publication["deployment"])
                or ("evidence_digest" in publication and not matches(DIGEST, publication["evidence_digest"]))):
            raise OperationError(400, "invalid_image_publication")
        route = routes.get(publication["deployment"])
        if not route or route["publisher_role_id"] != actor.split(":", 1)[0]:
            raise OperationError(403, "registry_not_enrolled")
        if (publication["source_repository"] != route["source_repository"]
                or publication["policy_revision"] != route["policy_revision"]):
            raise OperationError(409, "publication_binding_changed")
        private_route = getattr(self.server, "ssm_routes", {}).get(project)
        intent = {"publication": publication, "actor": actor}
        if private_route and private_route.accepts(publication):
            if "evidence_digest" not in publication:
                raise OperationError(400, "image_evidence_required")
            intent["ssm_scope"] = private_route.scope()
        self.respond(*operations.submit(body["request_id"], body["digest"], **intent))

    def submit_operation(self, operations, request_id, digest, actor):
        canary = getattr(self.server, "canary", None)
        if canary and operations.project == canary.config["project"] and request_id != canary.config["request_id"]:
            raise OperationError(409, "canary_request_not_enrolled")
        return super().submit_operation(operations, request_id, digest, actor)

    def operations_for(self, project):
        return self.server.operations.get(project)

    def require_role(self, project, role):
        headers = self.headers.get_all("X-JAWS-Principal", [])
        match = SESSION_ID.fullmatch(headers[0]) if len(headers) == 1 else None
        roles = self.server.grants[project].get(match[1], []) if match else []
        if role not in roles and not (role == "reader" and roles == ["worker"]):
            raise OperationError(403, "forbidden")
        return match[0]

    def require_worker(self, project):
        self.require_role(project, "worker")
        raise OperationError(409, "dispatch_paused")


class PrivateServer(ThreadingHTTPServer):
    def finish_request(self, request, client_address):
        request.settimeout(5)
        try:
            with self.tls.wrap_socket(request, server_side=True) as connection:
                super().finish_request(connection, client_address)
        except (ssl.SSLError, TimeoutError, ConnectionError):
            # TLS failures and disconnected clients are isolated to this request thread.
            return


def tls_context(env):
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    context.verify_mode = ssl.CERT_REQUIRED
    context.load_verify_locations(cadata=required(env, "BEACON_PROXY_CA"))
    with TemporaryDirectory() as directory:
        certificate = Path(directory) / "server.pem"
        # These files are created inside a directory accessible only to this process user.
        certificate.write_text(required(env, "BEACON_SERVER_PEM"))
        context.load_cert_chain(certificate)
    return context


def verify_runtime_role(run):
    access = run("""
        SELECT current_user = 'beacon_runtime' AS runtime,
               has_schema_privilege('beacon_local', 'CREATE') AS create_schema_objects,
               has_table_privilege('beacon_local.events', 'UPDATE,DELETE,TRUNCATE') AS change_history
    """)[0]
    if access != {"runtime": "t", "create_schema_objects": "f", "change_history": "f"}:
        raise ValueError("Private Beacon requires the restricted PostgreSQL runtime role")


def main(env):
    if env.get("BEACON_DISPATCH_ENABLED") != "false":
        raise SystemExit("Private Beacon requires BEACON_DISPATCH_ENABLED=false")
    try:
        port = int(env.get("BEACON_PORT", "8443"))
        fingerprint = required(env, "BEACON_PROXY_FINGERPRINT")
        if not 1 <= port <= 65535 or not re.fullmatch(r"[a-f0-9]{64}", fingerprint):
            raise ValueError("Provide a valid API port and proxy SHA-256 certificate fingerprint")
        grants = load_grants(required(env, "BEACON_PROJECT_GRANTS"))
        tls = tls_context(env)
        held_promotions = load_held_promotions(env.get("BEACON_HELD_PROMOTIONS", "[]"), grants)
        database = Postgres(database_dsn(env))
        with database.transaction(read_only=True) as run:
            verify_runtime_role(run)
            schema_build = check_startup(run, managed_only=True)
        settings = SimpleNamespace(legacy_readback_enabled=False)
        canary_config = config_from_env(env)
        ci_publishers = load_ci_publishers(env.get("BEACON_CI_PUBLISHERS", "{}"), grants)
        ssm_routes = load_routes(env.get("BEACON_SSM_ROUTES", "{}"), grants, ci_publishers,
                                 env.get("AWS_REGION") or env.get("AWS_DEFAULT_REGION"))
        promotion_routes = load_promotion_routes(
            env.get("BEACON_PROMOTION_EXECUTIONS", "{}"), grants, held_promotions,
            env.get("AWS_REGION") or env.get("AWS_DEFAULT_REGION"))
        if set(route.worker_arn for route in promotion_routes.values()) & set(route.worker_arn for route in ssm_routes.values()):
            raise ValueError("Production execution requires its own numbered Worker version")
        if canary_config and (canary_config["project"] in ci_publishers or canary_config["project"] in promotion_routes):
            raise ValueError("The canary and CI publishing require distinct projects")
        operations = {
            project: Operations(database, SimpleNamespace(
                project=project, poll_seconds=30, bake_seconds=1800,
                max_observation_gap_seconds=120, claim_seconds=120 if project in ssm_routes else 60,
                legacy_admission_guard_enabled=False,
            ), schema_build=schema_build)
            for project in grants
        }
        canary = None
        if canary_config:
            project = canary_config["project"]
            roles = list(grants.get(project, {}).values())
            if roles.count(["worker"]) != 1 or roles.count(["canary_operator"]) != 1:
                raise ValueError("Canary requires one distinct Worker and one dedicated operator")
            canary = aws_canary(canary_config, operations[project])
    except (ValueError, OSError, RuntimeError) as error:
        raise SystemExit(str(error)) from error

    stop = threading.Event()
    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, lambda *_: stop.set())
    with PrivateServer(("0.0.0.0", port), PrivateHandler) as server:
        server.timeout = 0.2
        server.settings = settings
        server.grants = grants
        server.operations = operations
        server.canary = canary
        server.ci_publishers = ci_publishers
        server.ssm_routes = ssm_routes
        server.promotions = {project: Promotion(operations[project], route) for project, route in promotion_routes.items()}
        server.tls = tls
        server.proxy_fingerprint = fingerprint
        if held_promotions:
            with database.transaction() as run:
                for binding in held_promotions:
                    operations[binding["project"]].record_held_promotion(run, binding)
        for promotion in server.promotions.values():
            with database.transaction() as run:
                promotion.enroll(run)
        poller = None
        if ssm_routes or server.promotions:
            poller = threading.Thread(target=wake_ssm_due, args=(operations, ssm_routes, stop, server.promotions), daemon=True)
            poller.start()
        try:
            while not stop.is_set():
                server.handle_request()
        finally:
            stop.set()
            if poller:
                poller.join(timeout=8)
