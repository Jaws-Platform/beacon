"""The stand-in must refuse what AWS would refuse, or the rehearsal proves nothing."""

import json
import tempfile
import threading
import time
import unittest
from pathlib import Path

import aws

POLICY = {"Statement": [
    {"Effect": "Allow", "Action": "ssm:SendCommand", "Resource": ["arn:aws:ssm:us-east-1:222222222222:document/apply", "arn:aws:ec2:us-east-1:222222222222:instance/i-dev"]},
    {"Effect": "Allow", "Action": "ssm:GetCommandInvocation", "Resource": "*", "Condition": {"StringEquals": {"aws:RequestedRegion": "us-east-1"}}},
    {"Effect": "Allow", "Action": "ecr:DescribeImages", "Resource": "arn:aws:ecr:us-east-1:222222222222:repository/app"}]}
DIGEST = "sha256:" + "b" * 64


class StandinTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        aws.WORLD = Path(folder.name)
        for name in ("faults", "log"):
            (aws.WORLD / name).mkdir()
        self.runs = []
        config = {
            "worker_key": "AKIAWORKER", "worker_arn": "arn:aws:lambda:us-east-1:111111111111:function:worker:7",
            "stages": {"dev": {"account": "222222222222", "role": "arn:aws:iam::222222222222:role/release", "instance": "i-dev", "repository": "222222222222.dkr.ecr.us-east-1.amazonaws.com/app"},
                       "prod": {"account": "333333333333", "role": "arn:aws:iam::333333333333:role/release", "instance": "i-prod", "repository": "333333333333.dkr.ecr.us-east-1.amazonaws.com/app"}},
            "documents": {name: {"version": "3", "sha256": "aa", "step": name, "content": {"parameters": {"Attempt": {"allowedPattern": "^[a-z]+$"}}}} for name in ("apply", "observe")},
            "principals": {"AKIAWORKER": {"role": "worker", "id": "AROAWORKER"}, "AKIACI": {"role": "publisher", "id": "AROACI"}, "AKIAOWNER": {"role": "owner", "id": "AROAOWNER"}},
        }
        self.aws = aws.AWS(config, self.forward, lambda *run: self.runs.append(run) or (1, "x" * 30000))
        self.key = self.assume(POLICY)

    def forward(self, event, _context):
        return {"statusCode": 200, "body": json.dumps({"action": "deploy", "approval": {"payload": "p"}, "caller": event["requestContext"]["identity"]["caller"]})}

    def call(self, service, operation, key, body):
        headers = {"Authorization": f"AWS4-HMAC-SHA256 Credential={key}/x", "X-Amz-Target": f"Fixture.{operation}"}
        return json.loads(self.aws.answer(f"{service}.us-east-1.amazonaws.com", "POST", "/", headers, json.dumps(body))[2])

    def assume(self, policy, role="arn:aws:iam::222222222222:role/release", caller="AKIAWORKER"):
        self.aws.sessions.sts(caller, {"Action": "AssumeRole", "RoleArn": role, "RoleSessionName": "s", "Policy": json.dumps(policy)})
        return list(self.aws.sessions.issued)[-1]

    def send(self, key=None, **changes):
        body = {"DocumentName": "arn:aws:ssm:us-east-1:222222222222:document/apply", "DocumentVersion": "3", "DocumentHash": "aa",
                "DocumentHashType": "Sha256", "InstanceIds": ["i-dev"], "Parameters": {"Attempt": ["one"]}} | changes
        return self.call("ssm", "SendCommand", key or self.key, body)["Command"]["CommandId"]

    def refuses(self, code, call, *args, **kwargs):
        with self.assertRaises(aws.Refused) as caught:
            call(*args, **kwargs)
        self.assertEqual(caught.exception.code, code)

    def test_a_document_must_be_the_pinned_one(self):
        self.refuses("InvalidDocumentVersion", self.send, DocumentVersion="4")
        self.refuses("InvalidDocumentContent", self.send, DocumentHash="bb")
        self.refuses("InvalidParameters", self.send, Parameters={"Attempt": ["One"]})
        self.refuses("InvalidParameters", self.send, Parameters={"Attempt": ["one"], "Mode": ["deploy"]})
        self.assertEqual(self.runs, [])

    def test_the_session_policy_holds(self):
        self.refuses("AccessDeniedException", self.send, DocumentName="arn:aws:ssm:us-east-1:222222222222:document/observe")
        self.refuses("AccessDeniedException", self.send, InstanceIds=["i-prod"])
        self.refuses("AccessDeniedException", self.send, key="AKIAWORKER")
        self.refuses("AccessDeniedException", self.call, "ecr", "DescribeImages", self.key, {"registryId": "222222222222", "repositoryName": "other", "imageIds": [{"imageDigest": DIGEST}]})
        self.refuses("AccessDenied", self.assume, POLICY, caller="AKIACI")
        self.refuses("AccessDenied", self.assume, POLICY, role="arn:aws:iam::222222222222:role/other")

    def test_a_command_is_seen_after_a_moment_and_keeps_its_output(self):
        command = self.send()
        look = {"CommandId": command, "InstanceId": "i-dev"}
        self.refuses("InvocationDoesNotExist", self.call, "ssm", "GetCommandInvocation", self.key, look)
        time.sleep(1.1)
        seen = self.call("ssm", "GetCommandInvocation", self.key, look)
        self.assertEqual((seen["Status"], seen["ResponseCode"], len(seen["StandardOutputContent"])), ("Failed", 1, 24000))
        self.refuses("InvocationDoesNotExist", self.call, "ssm", "GetCommandInvocation", self.key, look | {"InstanceId": "i-prod"})

    def test_an_image_can_be_missing(self):
        body = {"registryId": "222222222222", "repositoryName": "app", "imageIds": [{"imageDigest": DIGEST}]}
        self.assertEqual(self.call("ecr", "DescribeImages", self.key, body)["imageDetails"][0]["imageDigest"], DIGEST)
        (aws.WORLD / "faults" / "ecr-missing-dev").touch()
        self.refuses("ImageNotFoundException", self.call, "ecr", "DescribeImages", self.key, body)

    def test_an_invocation_that_fails_comes_back_later(self):
        function = self.aws.function
        function.invoke("{}")
        first = function.next()
        function.add({"id": "second", "payload": "{}", "tries": 0}, 0)
        self.assertEqual(function.next()["id"], "second")  # The first died with its Worker.
        again = function.queue[0]
        self.assertEqual((again[1]["id"], again[1]["tries"]), (first["id"], 1))
        self.assertAlmostEqual(again[0] - time.time(), 60, delta=2)

    def test_a_held_call_is_never_answered(self):
        hold = aws.WORLD / "faults" / "hold-report"
        hold.write_text("deploy")
        claim = ("private123", "AKIAWORKER", "POST", "/control/v1/projects/app/operations/12345678-1234-1234-1234-123456789abc/claim", "{}")
        report = claim[:3] + (claim[3].replace("claim", "report"), "{}")
        self.aws.gateway.call(*claim)
        result = []
        def call():
            try:
                result.append(self.aws.gateway.call(*report))
            except aws.Broken:
                result.append("broken")
        waiting = threading.Thread(target=call)
        waiting.start()
        time.sleep(0.3)
        self.assertEqual(result, [])
        hold.unlink()
        waiting.join(5)
        self.assertEqual(result, ["broken"])
        self.assertEqual(self.aws.gateway.call(*report)[0], 200)

    def test_the_public_api_names_its_callers(self):
        one = "/control/v1/projects/app/operations/12345678-1234-1234-1234-123456789abc"
        for role, method, path, status in (
                ("OWNER", "POST", one + "/approval", 200), ("OWNER", "GET", one, 200), ("CI", "GET", one, 200),
                ("CI", "POST", one + "/approval", 403), ("OWNER", "POST", "/control/v1/projects/app/operations", 403),
                ("WORKER", "POST", one + "/claim", 403), ("OWNER", "GET", one + "/events", 403)):
            self.assertEqual(self.aws.gateway.call("public123", "AKIA" + role, method, path, "")[0], status, (role, method, path))

    def test_a_faulty_beacon_can_drop_the_approval(self):
        claim = ("private123", "AKIAWORKER", "POST", "/control/v1/projects/app/operations/12345678-1234-1234-1234-123456789abc/claim", "{}")
        self.assertIsNotNone(json.loads(self.aws.gateway.call(*claim)[1])["approval"])
        (aws.WORLD / "faults" / "claim-without-approval").touch()
        self.assertIsNone(json.loads(self.aws.gateway.call(*claim)[1])["approval"])


if __name__ == "__main__":
    unittest.main()
