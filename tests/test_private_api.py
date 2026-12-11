import hashlib
import http.client
import json
import ssl
import threading
import unittest
from contextlib import contextmanager
from types import SimpleNamespace
from unittest.mock import Mock

from private_api import PrivateHandler, PrivateServer, load_ci_publishers, load_grants
from private_ssm import load_routes


OPERATOR = "AROAABCDEFGHIJKLMN12"
WORKER = "AROAABCDEFGHIJKLMN34"
PUBLISHER = "AROAABCDEFGHIJKLMN56"
OPERATION = "00000000-0000-0000-0000-000000000000"


class PeerSocket:
    def __init__(self, socket, certificate):
        self.socket = socket
        self.certificate = certificate

    def getpeercert(self, binary_form=False):
        return self.certificate

    def __getattr__(self, name):
        return getattr(self.socket, name)


class TestPrivateAPI(unittest.TestCase):
    def setUp(self):
        # Exercise the real HTTP decisions with the peer identity set by the simulated TLS layer.
        self.operations = Mock()
        self.operations.lookup.return_value = {"project": "orchard", "operation_id": OPERATION}
        self.operations.submit.return_value = (201, {"operation_id": OPERATION})
        self.server = PrivateServer(("127.0.0.1", 0), PrivateHandler)
        self.server.settings = SimpleNamespace(legacy_readback_enabled=False)
        self.server.operations = {"orchard": self.operations, "meadow": Mock()}
        self.server.grants = load_grants(json.dumps({
            "orchard": {OPERATOR: ["reader", "submitter"], WORKER: ["worker"]},
            "meadow": {OPERATOR: ["reader"]},
        }))
        self.server.proxy_fingerprint = hashlib.sha256(b"verified-proxy").hexdigest()

        @contextmanager
        def wrap_socket(socket, *, server_side):
            yield PeerSocket(socket, self.peer)
        self.peer = b"verified-proxy"
        self.server.tls = SimpleNamespace(wrap_socket=wrap_socket)
        self.thread = threading.Thread(target=self.server.serve_forever)
        self.thread.start()
        self.addCleanup(self.stop)

    def stop(self):
        self.server.shutdown()
        self.thread.join()
        self.server.server_close()

    def request(self, method, project, suffix="", actor=WORKER, body=None):
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=2)
        try:
            connection.request(method, f"/v1/projects/{project}/operations{suffix}", body,
                               {"X-JAWS-Principal": actor + ":job-session"})
            reply = connection.getresponse()
            raw = reply.read()
            return reply.status, json.loads(raw) if raw else None
        finally:
            connection.close()

    def test_worker_reads_its_own_project_and_cannot_claim_or_report(self):
        suffix = "/" + OPERATION
        self.assertEqual(self.request("GET", "orchard", suffix)[0], 200)
        self.assertEqual(self.request("GET", "meadow", suffix)[0], 403)
        self.assertEqual(self.request("POST", "orchard", suffix + "/claim", body="{}"),
                         (409, {"error": "dispatch_paused"}))
        self.assertEqual(self.request("POST", "orchard", suffix + "/report", body="{}"),
                         (409, {"error": "dispatch_paused"}))
        self.operations.claim.assert_not_called()
        self.operations.report.assert_not_called()

    def test_audit_actor_and_peer_certificate_pin(self):
        body = json.dumps({"request_id": "request-1", "digest": "sha256:" + "a" * 64})
        self.assertEqual(self.request("POST", "orchard", actor=OPERATOR, body=body)[0], 201)
        self.operations.submit.assert_called_once_with("request-1", "sha256:" + "a" * 64,
                                                      actor=OPERATOR + ":job-session")
        self.peer = b"different-client"
        self.assertEqual(self.request("GET", "orchard", "/" + OPERATION)[0], 403)

    def test_publisher_has_only_bound_admission(self):
        repo = "111111111111.dkr.ecr.us-east-1.amazonaws.com/weather"
        self.server.grants["orchard"][PUBLISHER] = ["publisher"]
        self.server.ci_publishers = load_ci_publishers(json.dumps({"orchard": {"service": {
            "publisher_role_id": PUBLISHER, "source_repository": repo, "policy_revision": "reviewed-2",
        }}}), self.server.grants)
        publication = {"deployment": "service", "source_repository": repo, "policy_revision": "reviewed-2"}
        body = {"request_id": "run-1", "digest": "sha256:" + "a" * 64, "publication": publication}
        self.assertEqual(self.request("POST", "orchard", actor=PUBLISHER, body=json.dumps(body))[0], 201)
        self.operations.submit.assert_called_once_with(
            "run-1", body["digest"], actor=PUBLISHER + ":job-session", publication=publication,
        )
        for changed in ({"source_repository": repo + "/wrong"}, {"policy_revision": "older"}, {"deployment": "other"}):
            with self.subTest(changed=changed):
                wrong = body | {"publication": publication | changed}
                self.assertIn(self.request("POST", "orchard", actor=PUBLISHER, body=json.dumps(wrong))[0], {403, 409})
        self.assertEqual(self.request("POST", "orchard", actor=OPERATOR, body=json.dumps(body))[0], 403)
        self.assertEqual(self.request("GET", "orchard", actor=PUBLISHER)[0], 403)
        self.assertEqual(self.request("POST", "orchard", "/" + OPERATION + "/claim", actor=PUBLISHER, body="{}")[0], 403)
        self.assertEqual(self.request("POST", "meadow", actor=PUBLISHER, body=json.dumps(body))[0], 403)
        self.assertEqual(self.operations.submit.call_count, 1)

    def test_ssm_dispatch_uses_only_the_enrolled_worker_and_requires_evidence(self):
        repo = "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather"
        self.server.grants["orchard"][PUBLISHER] = ["publisher"]
        self.server.ci_publishers = load_ci_publishers(json.dumps({"orchard": {"service": {
            "publisher_role_id": PUBLISHER, "source_repository": repo, "policy_revision": "reviewed-2",
        }}}), self.server.grants)
        raw_route = {"deployment": "service", "worker_arn": "arn:aws:lambda:us-east-1:111111111111:function:fixture:4",
                     "binding_digest": "sha256:" + "b" * 64}
        self.server.ssm_routes = load_routes(json.dumps({"orchard": raw_route}),
                                            self.server.grants, self.server.ci_publishers, "us-east-1")
        route = self.server.ssm_routes["orchard"]
        publication = {"deployment": "service", "source_repository": repo, "policy_revision": "reviewed-2"}
        body = {"request_id": "run-1", "digest": "sha256:" + "a" * 64, "publication": publication}
        self.assertEqual(self.request("POST", "orchard", actor=PUBLISHER, body=json.dumps(body)),
                         (400, {"error": "image_evidence_required"}))
        publication["evidence_digest"] = "sha256:" + "e" * 64
        self.assertEqual(self.request("POST", "orchard", actor=PUBLISHER, body=json.dumps(body))[0], 201)
        self.operations.submit.assert_called_once_with("run-1", body["digest"], publication=publication,
                                                       actor=PUBLISHER + ":job-session", ssm_scope=route.scope())
        suffix = "/" + OPERATION
        self.operations.claim.return_value = None
        self.assertEqual(self.request("POST", "orchard", suffix + "/claim", body="{}"), (204, None))
        self.operations.claim.assert_called_once_with(OPERATION, ssm_scope=route.scope())
        self.assertEqual(self.request("POST", "orchard", suffix + "/claim", body="{}", actor=PUBLISHER)[0], 403)
        self.assertEqual(self.request("POST", "orchard", suffix + "/report", body="{}"),
                         (400, {"error": "invalid_ssm_report"}))
        report = {"attempt_id": OPERATION, "claim_version": 1, "observed_digest": body["digest"],
                  "revision": "rev-2", "gate_command_id": OPERATION, "gate_outcome": "passed",
                  "gate_evidence_digest": "sha256:" + "c" * 64}
        self.assertEqual(self.request("POST", "orchard", suffix + "/report", body=json.dumps(report)), (204, None))
        self.operations.report_ssm.assert_called_once_with(OPERATION, report, route.scope())
        for invalid in (raw_route | {"worker_arn": raw_route["worker_arn"].rsplit(":", 1)[0]},
                        raw_route | {"deployment": "other"}):
            with self.assertRaises(ValueError):
                load_routes(json.dumps({"orchard": invalid}), self.server.grants, self.server.ci_publishers, "us-east-1")

    def test_worker_principal_cannot_receive_another_project_or_permission(self):
        for bindings in ({"orchard": {WORKER: ["worker", "issuer"]}},
                         {"orchard": {WORKER: ["worker"]}, "meadow": {WORKER: ["reader"]}}):
            with self.subTest(bindings=bindings), self.assertRaises(ValueError):
                load_grants(json.dumps(bindings))


if __name__ == "__main__":
    unittest.main()
