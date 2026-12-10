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

from local_api import DIGEST, Handler, LABEL, database_dsn, matches, required
from local_operations import OperationError, Operations
from local_postgres import Postgres
from local_schema_version import check_startup
from private_canary import ROUTE as CANARY_ROUTE, UUID, aws_canary, config_from_env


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
            return super().route()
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
        self.respond(*operations.submit(body["request_id"], body["digest"], actor=actor, publication=publication))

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
        database = Postgres(database_dsn(env))
        with database.transaction(read_only=True) as run:
            verify_runtime_role(run)
            schema_build = check_startup(run, managed_only=True)
        settings = SimpleNamespace(legacy_readback_enabled=False)
        canary_config = config_from_env(env)
        ci_publishers = load_ci_publishers(env.get("BEACON_CI_PUBLISHERS", "{}"), grants)
        if canary_config and canary_config["project"] in ci_publishers:
            raise ValueError("The canary and CI publishing require distinct projects")
        operations = {
            project: Operations(database, SimpleNamespace(
                project=project, poll_seconds=30, bake_seconds=1800,
                max_observation_gap_seconds=120, claim_seconds=60, legacy_admission_guard_enabled=False,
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
        server.tls = tls
        server.proxy_fingerprint = fingerprint
        while not stop.is_set():
            server.handle_request()
