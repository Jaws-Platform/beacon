"""AWS as the released programs see it, inside one closed Docker network.

Answers for STS, ECR, Systems Manager, Lambda and the two API gateways under
their real host names. The gateways hand each request to the real proxy of
Release Tooling. Lambda gives each wake to the real Worker over the runtime
API. Systems Manager hands each command to the agent of a host container.

It does not verify request signatures: the access key in a request says who
asks. It does enforce the session policy that the Worker asked for, and every
document's version, hash and parameters. A fault is a file in /world/faults.
"""

import collections
import fnmatch
import hashlib
import http.server
import json
import os
import re
import ssl
import sys
import threading
import time
import types
import urllib.parse
import urllib.request
import uuid
from pathlib import Path

WORLD = Path(os.environ.get("WORLD", "/world"))
REGION = "us-east-1"
OUTPUT_LIMIT = 24000  # what GetCommandInvocation returns of a command's output
CALLER = re.compile(r"Credential=([A-Z0-9]+)/")


class Refused(Exception):
    """An error as AWS reports it."""

    def __init__(self, code, status=400):
        super().__init__(code)
        self.code, self.status = code, status


class Broken(Exception):
    """The connection ends without an answer."""


def fault(name, once=False):
    """The content of a switch, or None while it is off."""
    try:
        path = WORLD / "faults" / name
        text = path.read_text()
        if once:
            path.unlink()
        return text
    except FileNotFoundError:
        return None


class Hold:
    """Stops the Worker at a chosen call of a chosen action, so that a test can
    kill something there. After a pause the call goes on. After a hold it is
    never answered."""

    def __init__(self, log):
        self.log, self.action = log, None

    def __call__(self, call):
        for kind in ("pause", "hold"):
            if self.action and fault(f"{kind}-{call}") == self.action:
                self.log("held", call=call, action=self.action)
                # A pause for another action ends this one and waits for the next.
                action = self.action
                while fault(f"{kind}-{call}") == action:
                    time.sleep(0.05)
                if kind == "hold":
                    raise Broken


class Log:
    def __init__(self):
        self.lock = threading.Lock()

    def __call__(self, service, **fields):
        line = json.dumps({"at": round(time.time(), 3), "service": service} | fields)
        with self.lock, (WORLD / "log" / "aws.jsonl").open("a") as file:
            file.write(line + "\n")


class Sessions:
    """Roles that were assumed, with the policy that limits each session."""

    def __init__(self, config):
        self.config, self.issued = config, {}

    def sts(self, caller, form):
        action = form["Action"]
        if action == "AssumeRole":
            stage = next((s for s in self.config["stages"].values() if s["role"] == form["RoleArn"]), None)
            if stage is None or caller != self.config["worker_key"]:
                raise Refused("AccessDenied", 403)
            key = "ASIA" + uuid.uuid4().hex[:16].upper()
            name = stage["role"].rsplit("/", 1)[1]
            self.issued[key] = {
                "account": stage["account"], "policy": json.loads(form["Policy"])["Statement"],
                "arn": f"arn:aws:sts::{stage['account']}:assumed-role/{name}/{form['RoleSessionName']}",
            }
            body = (f"<Credentials><AccessKeyId>{key}</AccessKeyId><SecretAccessKey>fixture</SecretAccessKey>"
                    "<SessionToken>fixture</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials>")
        elif action == "GetCallerIdentity" and caller in self.issued:
            body = "<Account>{account}</Account><Arn>{arn}</Arn>".format(**self.issued[caller])
        else:
            raise Refused("AccessDenied", 403)
        return f"<{action}Response><{action}Result>{body}</{action}Result></{action}Response>"

    def allow(self, caller, action, *resources):
        """Every resource of a call must be allowed, as IAM requires."""
        session = self.issued.get(caller)
        if session is None:
            raise Refused("AccessDeniedException")
        for resource in resources:
            if not any(self.covers(s, action, resource) for s in session["policy"]):
                raise Refused("AccessDeniedException")
        return session["account"]

    @staticmethod
    def covers(statement, action, resource):
        def listed(value):
            return value if isinstance(value, list) else [value]
        conditions = statement.get("Condition", {})
        region = conditions.get("StringEquals", {}).get("aws:RequestedRegion", REGION)
        return (statement["Effect"] == "Allow" and region == REGION and set(conditions) <= {"StringEquals"}
                and any(fnmatch.fnmatchcase(action, a) for a in listed(statement["Action"]))
                and any(fnmatch.fnmatchcase(resource, r) for r in listed(statement["Resource"])))


class Registry:
    def __init__(self, config, sessions):
        self.config, self.sessions = config, sessions

    def describe(self, caller, body):
        registry, name = body["registryId"], body["repositoryName"]
        account = self.sessions.allow(caller, "ecr:DescribeImages", f"arn:aws:ecr:{REGION}:{registry}:repository/{name}")
        stage = next((key for key, s in self.config["stages"].items()
                      if s["repository"] == f"{registry}.dkr.ecr.{REGION}.amazonaws.com/{name}"), None)
        if account != registry or stage is None:
            raise Refused("RepositoryNotFoundException")
        digest = body["imageIds"][0]["imageDigest"]
        if fault(f"ecr-missing-{stage}") is not None:
            raise Refused("ImageNotFoundException")
        return {"imageDetails": [{"registryId": registry, "repositoryName": name, "imageDigest": digest}]}


class Commands:
    """Run Command: checks a request, then lets the host's agent run the document."""

    def __init__(self, config, sessions, log, deliver=None):
        self.config, self.sessions, self.log = config, sessions, log
        self.deliver = deliver or self.agent
        self.sent = {}

    def send(self, caller, body):
        arn, instances = body["DocumentName"], body["InstanceIds"]
        name = arn.rsplit("/", 1)[1]
        stage = next((key for key, s in self.config["stages"].items() if [s["instance"]] == instances), None)
        account = self.config["stages"][stage]["account"] if stage else "unknown"
        session = self.sessions.allow(caller, "ssm:SendCommand", arn, f"arn:aws:ec2:{REGION}:{account}:instance/{instances[0]}")
        pinned = self.config["documents"].get(name)
        if session != account or arn != f"arn:aws:ssm:{REGION}:{account}:document/{name}" or pinned is None:
            raise Refused("InvalidDocument")
        if body["DocumentVersion"] != pinned["version"]:
            raise Refused("InvalidDocumentVersion")
        if body["DocumentHashType"] != "Sha256" or body["DocumentHash"] != pinned["sha256"]:
            raise Refused("InvalidDocumentContent")
        parameters, declared = body["Parameters"], pinned["content"]["parameters"]
        if set(parameters) != set(declared) or not all(
                len(values) == 1 and re.fullmatch(declared[key]["allowedPattern"], values[0]) for key, values in parameters.items()):
            raise Refused("InvalidParameters")
        refused = fault(f"{pinned['step']}-refused-{stage}")
        if refused is not None:
            raise Refused(refused)
        if fault(f"host-offline-{stage}") is not None:
            raise Refused("InvalidInstanceId")  # The agent does not answer Systems Manager.
        command = str(uuid.uuid4())
        values = {key: value[0] for key, value in parameters.items()}
        step = pinned["step"]
        self.sent[command] = record = {"stage": stage, "version": pinned["version"], "at": time.time(), "status": "Pending",
                                       "code": -1, "output": "", "instance": instances[0], "account": account}
        self.log("ssm", sent=step, stage=stage, command=command, **values)
        delay = 0.0
        if step == "apply":
            if fault(f"apply-lost-{stage}") is not None:
                return self.receipt(command)
            delay = float(fault(f"apply-late-{stage}", once=True) or 0)
        if fault(f"host-silent-{stage}") is None:
            threading.Thread(target=self.run, args=(record, pinned["content"], values, delay, command, step), daemon=True).start()
        if step == "apply" and fault(f"apply-breaks-{stage}", once=True) is not None:
            raise Broken
        return self.receipt(command)

    @staticmethod
    def receipt(command):
        return {"Command": {"CommandId": command}}

    def run(self, record, document, values, delay, command, step):
        time.sleep(delay)
        record["status"] = "InProgress"
        self.log("ssm", delivered=step, stage=record["stage"], command=command, attempt=values["Attempt"])
        code, output = self.deliver(record["stage"], document, values)
        record.update(status="Success" if code == 0 else "Failed", code=code, output=output[:OUTPUT_LIMIT])
        self.log("ssm", finished=step, stage=record["stage"], command=command, code=code)

    @staticmethod
    def agent(stage, document, values):
        request = urllib.request.Request(f"http://host-{stage}:8700/", json.dumps({"document": document, "values": values}).encode())
        try:
            with urllib.request.urlopen(request, timeout=7200) as reply:
                answer = json.load(reply)
            return answer["code"], answer["output"]
        except OSError as error:
            return 1, f"agent: {error}"

    def invocation(self, caller, body):
        account = self.sessions.allow(caller, "ssm:GetCommandInvocation", "*")
        record = self.sent.get(body["CommandId"])
        # Right after SendCommand the invocation does not exist yet.
        if record is None or record["instance"] != body["InstanceId"] or record["account"] != account or time.time() - record["at"] < 1:
            raise Refused("InvocationDoesNotExist")
        return {"CommandId": body["CommandId"], "InstanceId": record["instance"], "DocumentVersion": record["version"],
                "Status": record["status"], "ResponseCode": record["code"], "StandardOutputContent": record["output"]}


class Function:
    """One published Worker version with a reserved concurrency of one.

    An asynchronous invocation that fails is tried again after one minute and
    after two. One that is still running when the Worker asks for the next has
    died with its container.
    """

    TIMEOUT = 150

    def __init__(self, arn, log):
        self.arn, self.log = arn, log
        self.ready = threading.Condition()
        self.queue = collections.deque()
        self.running = None

    def invoke(self, payload):
        self.add({"id": str(uuid.uuid4()), "payload": payload, "tries": 0}, 0)
        if fault("wake-twice") is not None:
            self.add({"id": str(uuid.uuid4()), "payload": payload, "tries": 0}, 0)

    def add(self, event, delay):
        with self.ready:
            self.queue.append((time.time() + delay, event))
            self.ready.notify_all()

    def next(self):
        with self.ready:
            if self.running:
                self.failed("the Worker died")
            while True:
                now = time.time()
                due = next((entry for entry in self.queue if entry[0] <= now), None)
                if due and fault("worker-paused") is None:
                    self.queue.remove(due)
                    self.running = due[1] | {"until": now + self.TIMEOUT}
                    self.log("lambda", started=self.running["id"])
                    return self.running
                self.ready.wait(0.25)

    def failed(self, why):
        event, self.running = self.running, None
        self.log("lambda", failed=event["id"], why=why)
        if event["tries"] < 2:
            self.add({"id": event["id"], "payload": event["payload"], "tries": event["tries"] + 1}, 60 * (event["tries"] + 1))

    def done(self, request, error):
        with self.ready:
            if not self.running or self.running["id"] != request:
                return
            if time.time() > self.running["until"]:
                self.log("lambda", overtime=request)  # Lambda would have ended it before.
            if error is None:
                self.log("lambda", finished=request)
                self.running = None
            else:
                self.failed(error)


class Gateway:
    """Both REST APIs. IAM decides who may call, and the real proxy what is forwarded."""

    PRIVATE, PUBLIC = "private123", "public123"
    # As Release Tooling's policies give them, without the project.
    PRIVATE_ROUTES = {("GET", "operations/ID"): "worker", ("POST", "operations/ID/claim"): "worker", ("POST", "operations/ID/report"): "worker"}
    PUBLIC_ROUTES = {
        ("POST", "operations"): "publisher", ("GET", "operations/ID"): "publisher owner", ("POST", "operations/ID/approval"): "owner",
        ("POST", "operations/ID/cancel"): "owner", ("POST", "operations/ID/retry"): "owner",
    }

    def __init__(self, config, log, forward, hold):
        self.config, self.log, self.forward, self.hold = config, log, forward, hold

    def call(self, api, caller, method, path, body):
        principal = self.config["principals"].get(caller)
        stage, _, path = path.removeprefix("/").partition("/")
        path = "/" + path
        shape = re.sub(r"^/v1/projects/[^/]+/", "", path)
        shape = re.sub(r"operations/[a-f0-9-]{36}", "operations/ID", shape)
        allowed = {self.PRIVATE: self.PRIVATE_ROUTES, self.PUBLIC: self.PUBLIC_ROUTES}[api].get((method, shape), "").split()
        if principal and shape.endswith("/report"):
            self.hold("report")
        if principal is None or principal["role"] not in allowed or fault("gateway-down") is not None:
            status, text = (403, '{"message":"Forbidden"}') if fault("gateway-down") is None else (503, "")
        else:
            identity = {"caller": principal["id"] + ":rehearsal"} | ({"vpceId": "vpce-rehearsal"} if api == self.PRIVATE else {})
            reply = self.forward({
                "httpMethod": method, "path": path, "body": body, "isBase64Encoded": False, "queryStringParameters": None,
                "requestContext": {"apiId": api, "stage": stage, "identity": identity},
            }, None)
            status, text = reply["statusCode"], reply["body"]
            if shape.endswith("/claim") and status == 200:
                self.hold.action = json.loads(text)["action"]
                text = self.altered(text)
        self.log("gateway", api=api, role=principal and principal["role"], method=method, path=path, status=status,
                 body=body if shape.endswith("/report") else None, reply=text if shape.endswith("/claim") else None)
        return status, text

    @staticmethod
    def altered(text):
        """What a faulty Beacon would hand out."""
        instruction, altered = json.loads(text), json.loads(fault("claim-altered") or "{}")
        if altered.get("action") == instruction["action"]:
            instruction.update(altered["set"])
        return json.dumps(instruction)


class AWS:
    def __init__(self, config, forward, deliver=None):
        self.log = Log()
        self.sessions = Sessions(config)
        self.registry = Registry(config, self.sessions)
        self.commands = Commands(config, self.sessions, self.log, deliver)
        self.function = Function(config["worker_arn"], self.log)
        self.hold = Hold(self.log)
        self.gateway = Gateway(config, self.log, forward, self.hold)

    def answer(self, host, method, path, headers, body):
        """Return status, content type and text for one HTTPS request."""
        found = CALLER.search(headers.get("Authorization") or "")
        caller, service = found and found[1], host.split(".")[0]
        if ".execute-api." in host:
            status, text = self.gateway.call(service, caller, method, path, body)
            return status, "application/json", text
        if service == "api":
            service = "ecr"
        if fault(f"throttle-{service}") is not None:
            raise Refused("ThrottlingException") if service != "lambda" else Refused("TooManyRequestsException", 429)
        if service == "sts":
            self.hold("sts")
            return 200, "text/xml", self.sessions.sts(caller, dict(urllib.parse.parse_qsl(body)))
        if service == "lambda":
            arn = urllib.parse.unquote(path.split("/")[3])
            if caller != "AKIABEACON" or headers.get("X-Amz-Invocation-Type") != "Event":
                raise Refused("AccessDeniedException", 403)
            if arn != self.function.arn:
                raise Refused("ResourceNotFoundException", 404)
            self.function.invoke(body)
            return 202, "application/json", ""
        operation = (headers.get("X-Amz-Target") or "").rsplit(".", 1)[-1]
        act = {("ecr", "DescribeImages"): self.registry.describe, ("ssm", "SendCommand"): self.commands.send,
               ("ssm", "GetCommandInvocation"): self.commands.invocation}.get((service, operation))
        if act is None:
            raise Refused("UnknownOperationException")
        return 200, "application/x-amz-json-1.1", json.dumps(act(caller, json.loads(body)))


def https(aws):
    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def handle_request(self):
            host = self.headers["Host"].split(":")[0]
            body = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode()
            try:
                status, kind, text = aws.answer(host, self.command, self.path, self.headers, body)
            except Broken:
                self.close_connection = True
                self.connection.close()
                return
            except Refused as error:
                aws.log("refused", host=host, code=error.code)
                status, kind, text = error.status, "application/x-amz-json-1.1", json.dumps({"__type": error.code, "message": error.code})
                if host.startswith("sts."):
                    kind, text = "text/xml", f"<ErrorResponse><Error><Code>{error.code}</Code></Error></ErrorResponse>"
            data = text.encode()
            self.send_response(status)
            self.send_header("Content-Type", kind)
            self.send_header("X-Amzn-ErrorType", "" if status < 400 else json.loads(text).get("__type", "") if kind.endswith("1.1") else "")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        do_GET = do_POST = handle_request

    return Handler


def body_of(handler):
    """A request's body. The Worker's runtime sends its answer in chunks."""
    if handler.headers.get("Transfer-Encoding", "").lower() != "chunked":
        return handler.rfile.read(int(handler.headers.get("Content-Length") or 0))
    parts = []
    while size := int(handler.rfile.readline().split(b";")[0], 16):
        parts.append(handler.rfile.read(size))
        handler.rfile.readline()
    while handler.rfile.readline().strip():
        pass
    return b"".join(parts)


def runtime(function):
    """Lambda's runtime API, which the Worker polls."""
    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_GET(self):
            event = function.next()
            data = event["payload"].encode()
            self.send_response(200)
            for name, value in (("Aws-Request-Id", event["id"]), ("Deadline-Ms", int(event["until"] * 1000)), ("Invoked-Function-Arn", function.arn)):
                self.send_header("Lambda-Runtime-" + name, str(value))
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_POST(self):
            text = body_of(self).decode()
            parts = self.path.strip("/").split("/")
            function.done(parts[-2], text[-500:] if parts[-1] == "error" else None)
            self.send_response(202)
            self.send_header("Content-Length", "0")
            self.end_headers()

    return Handler


def real_proxy(config):
    """Release Tooling's proxy, with its only other dependency replaced."""
    secret = json.dumps(config["proxy_secret"])
    manager = types.SimpleNamespace(get_secret_value=lambda **_: {"SecretString": secret})
    sys.modules["boto3"] = types.SimpleNamespace(client=lambda _name: manager)
    sys.path.insert(0, "/artifacts")
    import proxy
    os.environ.update(API_ID=Gateway.PRIVATE, PUBLIC_API_ID=Gateway.PUBLIC, API_STAGE="control", API_ENDPOINT="vpce-rehearsal",
                      BEACON_HOST="beacon.tooling.internal", PROXY_TLS_SECRET="fixture")
    return proxy.handler


def main():
    config = json.loads((WORLD / "aws.json").read_text())
    for pinned in config["documents"].values():
        raw = Path("/artifacts", pinned["file"]).read_bytes()
        assert hashlib.sha256(raw).hexdigest() == pinned["sha256"]
        pinned["content"] = json.loads(raw)
    aws = AWS(config, real_proxy(config))
    threading.Thread(target=http.server.ThreadingHTTPServer(("", 9001), runtime(aws.function)).serve_forever, daemon=True).start()
    server = http.server.ThreadingHTTPServer(("", 443), https(aws))
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(WORLD / "aws.pem")
    server.socket = context.wrap_socket(server.socket, server_side=True, do_handshake_on_connect=False)
    print("ready", flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
