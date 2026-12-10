"""Loopback API and due-work scheduler for the first local deployment slice."""

import base64
import binascii
import http.client
import hmac
import json
import logging
import math
import re
import signal
import threading
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

from local_operations import OperationError, Operations
from local_postgres import DatabaseError, Postgres
from local_schema_version import check_startup


LOG = logging.getLogger("beacon.local")
LABEL = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,127}")
DIGEST = re.compile(r"sha256:[a-f0-9]{64}")
UUID = r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}"
LEGACY_ID = r"r-[a-f0-9]{64}"
OPERATION_PATH = re.compile(
    rf"/v1/projects/(?P<project>[^/]+)/operations(?:/(?P<id>{UUID}|{LEGACY_ID})(?:/(?P<action>[^/]+))?)?"
)


def required(env, key):
    if not env.get(key):
        raise ValueError(f"{key} is required")
    return env[key]


def loopback_url(value, schemes, name):
    url = urlsplit(value)
    if url.scheme not in schemes or url.hostname != "127.0.0.1" or not url.port or url.fragment:
        raise ValueError(f"{name} requires an explicit IPv4 loopback URL and port")
    return url


def database_dsn(env):
    url = loopback_url(required(env, "BEACON_DATABASE_URL"), ("postgresql", "postgres"), "BEACON_DATABASE_URL")
    if not url.path or url.query:
        raise ValueError("BEACON_DATABASE_URL requires a database path and no query parameters")
    # Pin the actual destination, including in environments that set PGHOSTADDR.
    return url._replace(query="hostaddr=127.0.0.1&connect_timeout=3&sslmode=disable").geturl()


@dataclass(frozen=True)
class Settings:
    port: int
    project: str
    database_url: str
    libpq_path: str | None
    wake_port: int | None
    wake_path: str | None
    tokens: dict[str, str]
    poll_seconds: float
    bake_seconds: float
    max_observation_gap_seconds: float
    dispatch_enabled: bool
    claim_seconds: float = 15
    wake_timeout_seconds: float = 3
    legacy_readback_enabled: bool = False
    legacy_admission_guard_enabled: bool = False

    @classmethod
    def from_env(cls, env):
        port = int(required(env, "BEACON_PORT"))
        if not 1 <= port <= 65535:
            raise ValueError("BEACON_PORT must be between 1 and 65535")
        project = required(env, "BEACON_PROJECT")
        if not LABEL.fullmatch(project):
            raise ValueError("BEACON_PROJECT must be a valid local project label")
        database_url = database_dsn(env)
        dispatch = env.get("BEACON_DISPATCH_ENABLED", "true")
        if dispatch not in ("true", "false"):
            raise ValueError("BEACON_DISPATCH_ENABLED must be true or false")
        legacy_readback = env.get("BEACON_LEGACY_READBACK_ENABLED", "false")
        if legacy_readback not in ("true", "false"):
            raise ValueError("BEACON_LEGACY_READBACK_ENABLED must be true or false")
        if legacy_readback == "true" and dispatch != "false":
            raise ValueError("Legacy readback requires BEACON_DISPATCH_ENABLED=false")
        legacy_guard = env.get("BEACON_LEGACY_ADMISSION_GUARD_ENABLED", "false")
        if legacy_guard not in ("true", "false"):
            raise ValueError("BEACON_LEGACY_ADMISSION_GUARD_ENABLED must be true or false")
        wake_port, wake_path = None, None
        keys = {"submitter": "BEACON_TOKEN_SUBMITTER"}
        if legacy_readback == "false":
            wake_url = loopback_url(required(env, "BEACON_WAKE_URL"), ("http",), "BEACON_WAKE_URL")
            if wake_url.username or wake_url.query or not wake_url.path:
                raise ValueError("BEACON_WAKE_URL requires an HTTP endpoint path without credentials or query parameters")
            wake_port, wake_path = wake_url.port, wake_url.path
            keys.update(worker="BEACON_TOKEN_WORKER", issuer="BEACON_TOKEN_ISSUER", wake="BEACON_WAKE_TOKEN")
        tokens = {role: required(env, key) for role, key in keys.items()}
        if legacy_readback == "false" and env.get("BEACON_TOKEN_CANCELLER"):
            tokens["canceller"] = env["BEACON_TOKEN_CANCELLER"]
        if len(set(tokens.values())) != len(tokens) or any(not re.fullmatch(r"[!-~]+", v) for v in tokens.values()):
            raise ValueError("Beacon role tokens must be distinct visible ASCII strings")
        intervals = [float(env.get(key, default)) for key, default in (
            ("BEACON_POLL_SECONDS", "0.25"), ("BEACON_BAKE_SECONDS", "4"),
            ("BEACON_MAX_OBSERVATION_GAP_SECONDS", "1.25"),
        )]
        if any(not math.isfinite(value) or not 0 < value < 3600 for value in intervals):
            raise ValueError("local Beacon intervals must be positive and less than an hour")
        if intervals[2] <= intervals[0]:
            raise ValueError("the maximum observation gap must exceed the poll interval")
        claim_seconds = float(env.get("BEACON_CLAIM_SECONDS", "15"))
        wake_timeout = float(env.get("BEACON_WAKE_TIMEOUT_SECONDS", "3"))
        if not 0 < wake_timeout < claim_seconds <= 120:
            raise ValueError("Beacon requires a positive wake timeout below the claim lease and a lease of at most two minutes")
        return cls(port, project, database_url, env.get("BEACON_LIBPQ_PATH"), wake_port,
                   wake_path, tokens, *intervals, dispatch == "true", claim_seconds, wake_timeout,
                   legacy_readback == "true", legacy_guard == "true")


def wake_due(operations, settings, stop):
    while not stop.is_set():
        try:
            for operation_id in operations.due():
                if stop.is_set():
                    return
                body = json.dumps({"project": settings.project, "operation_id": operation_id})
                connection = http.client.HTTPConnection("127.0.0.1", settings.wake_port, timeout=settings.wake_timeout_seconds)
                try:
                    connection.request("POST", settings.wake_path, body, {
                        "Authorization": f"Bearer {settings.tokens['wake']}", "Content-Type": "application/json",
                    })
                    response = connection.getresponse()
                    response.read()
                    if response.status // 100 != 2:
                        LOG.warning("wake returned status=%s operation_id=%s", response.status, operation_id)
                except OSError:
                    LOG.warning("local wake unavailable operation_id=%s", operation_id)
                finally:
                    connection.close()
        except DatabaseError:
            LOG.exception("local due-work query failed")
        stop.wait(settings.poll_seconds)


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.dispatch()

    def do_POST(self):
        self.dispatch()

    def log_message(self, message, *args):
        LOG.debug(message, *args)

    def respond(self, status, result=None):
        body = b"" if result is None else json.dumps(result).encode()
        try:
            self.send_response(status)
            if status == 405:
                self.send_header("Allow", "GET")
            if body:
                self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            if body:
                self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            # A lost response does not change an already-committed transition.
            LOG.debug("caller disconnected before receiving response")

    def read_body(self):
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= 16384:
                raise ValueError
            body = json.loads(self.rfile.read(length))
            if not isinstance(body, dict):
                raise ValueError
        except (UnicodeDecodeError, ValueError) as error:
            raise OperationError(400, "invalid_json_body") from error
        return body

    def require_role(self, project, role):
        if role == "reader":
            role = "submitter"
        auth = self.headers.get("Authorization", "").encode()
        token = self.server.settings.tokens.get(role)
        if not token or not hmac.compare_digest(auth, f"Bearer {token}".encode()):
            raise OperationError(403, "forbidden")
        return role

    def operations_for(self, project):
        return self.server.operations if project == self.server.settings.project else None

    def require_worker(self, project):
        self.require_role(project, "worker")

    def dispatch(self):
        try:
            self.route()
        except OperationError as error:
            self.respond(error.status, {"error": error.code})
        except DatabaseError:
            LOG.exception("local operation failed")
            self.respond(500, {"error": "database_error"})

    def submit_operation(self, operations, request_id, digest, actor):
        return operations.submit(request_id, digest, actor=actor)

    def submit_request(self, project, operations):
        actor = self.require_role(project, "submitter")
        body = self.read_body()
        if set(body) != {"request_id", "digest"} or not matches(LABEL, body["request_id"]) or not matches(DIGEST, body["digest"]):
            raise OperationError(400, "invalid_admission")
        self.respond(*self.submit_operation(operations, body["request_id"], body["digest"], actor))

    def route(self):
        if self.command == "GET" and self.path == "/healthz":
            self.respond(200, {"status": "ok"})
            return
        route = OPERATION_PATH.fullmatch(self.path)
        operations = self.operations_for(route["project"]) if route else None
        if operations is None:
            raise OperationError(404, "route_not_found")
        project = route["project"]
        operation_id, action = route["id"], route["action"]
        readback = self.server.settings.legacy_readback_enabled
        if readback and self.command != "GET":
            raise OperationError(405, "legacy_readback_only")
        if operation_id and re.fullmatch(LEGACY_ID, operation_id) and not readback:
            raise OperationError(404, "operation_not_found")
        if self.command == "GET":
            self.require_role(project, "reader")
            if not operation_id:
                self.respond(200, {"operations": operations.list()})
            elif action == "events":
                self.respond(200, {"events": operations.events(operation_id)})
            elif not action:
                self.respond(200, operations.lookup(operation_id))
            else:
                raise OperationError(404, "route_not_found")
        elif not operation_id:
            self.submit_request(project, operations)
        elif action == "approval":
            actor = self.require_role(project, "issuer")
            body = self.read_body()
            if set(body) != {"payload", "signature"} or not valid_envelope(body):
                raise OperationError(400, "invalid_approval_envelope")
            operations.add_approval(operation_id, body["payload"], body["signature"], actor=actor)
            self.respond(202, {"status": "awaiting_verification"})
        elif action == "cancel":
            actor = self.require_role(project, "canceller")
            if self.read_body():
                raise OperationError(400, "invalid_cancellation")
            self.respond(*operations.cancel(operation_id, actor=actor))
        elif action == "claim":
            self.require_worker(project)
            if self.read_body():
                raise OperationError(400, "invalid_claim")
            claim = operations.claim(operation_id)
            self.respond(200 if claim else 204, claim)
        elif action == "report":
            self.require_worker(project)
            body = self.read_body()
            if not valid_report(body):
                raise OperationError(400, "invalid_report")
            operations.report(operation_id, body)
            self.respond(204)
        else:
            raise OperationError(404, "route_not_found")


def matches(pattern, value):
    return isinstance(value, str) and pattern.fullmatch(value) is not None


def valid_envelope(body):
    try:
        return (0 < len(base64.b64decode(body["payload"], validate=True)) <= 1200
                and len(base64.b64decode(body["signature"], validate=True)) == 64)
    except (TypeError, ValueError, binascii.Error):
        return False


def valid_report(body):
    fields = {"claim_version", "attempt_id", "provider_action_id", "observed_digest", "healthy"}
    if not fields <= body.keys() or body.keys() - fields - {"approval_result"}:
        return False
    return (type(body["claim_version"]) is int and matches(re.compile(UUID), body["attempt_id"])
            and matches(LABEL, body["provider_action_id"]) and matches(DIGEST, body["observed_digest"])
            and type(body["healthy"]) is bool)


def main(env):
    try:
        settings = Settings.from_env(env)
        database = Postgres(settings.database_url, settings.libpq_path)
        if settings.legacy_readback_enabled:
            from legacy_readback import LegacyReadback

            operations = LegacyReadback(database, settings.project)
        else:
            with database.transaction() as run:
                schema_build = check_startup(run)
                if settings.legacy_admission_guard_enabled and not run("""
                    SELECT 1 FROM beacon_legacy.snapshot
                    WHERE singleton AND projects ? $1
                """, settings.project):
                    raise ValueError("Legacy admission guard requires a staged snapshot for the project")
            operations = Operations(database, settings, schema_build=schema_build)
    except (ValueError, OSError, DatabaseError) as error:
        raise SystemExit(str(error)) from error

    stop = threading.Event()
    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, lambda *_: stop.set())
    with ThreadingHTTPServer(("127.0.0.1", settings.port), Handler) as server:
        server.timeout = 0.2
        server.settings = settings
        server.operations = operations
        worker = None
        if settings.dispatch_enabled:
            worker = threading.Thread(target=wake_due, args=(server.operations, settings, stop), daemon=True)
            worker.start()
        try:
            while not stop.is_set():
                server.handle_request()
        finally:
            stop.set()
            if worker is not None:
                worker.join(timeout=4)
