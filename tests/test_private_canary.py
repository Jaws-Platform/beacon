import base64
from concurrent.futures import ThreadPoolExecutor
import json
import os
from types import SimpleNamespace
import unittest
from uuid import uuid4

from local_operations import OperationError, Operations
from local_postgres import Postgres
from private_canary import Canary, config_from_env, epoch


ACCOUNT = "111122223333"
REGION = "us-east-1"
PREFIX = f"arn:aws:lambda:{REGION}:{ACCOUNT}:function:"
CONFIG = {
    "project": "orchard", "request_id": "test-request", "run_id": "test-run", "worker_arn": PREFIX + "worker:3",
    "function_arn": PREFIX + "fruit", "alias": "qualify", "fence_bucket": "example-canary-fence",
    "issuer_key_arn": f"arn:aws:kms:{REGION}:{ACCOUNT}:key/10000000-0000-0000-0000-000000000001",
}
ACTOR = "AROAEXAMPLEWKR555:test"
SIGNATURE = base64.b64encode(b"f" * 256).decode()


def signed(operation_id, attempt_id, **overrides):
    grant = {name: CONFIG[name] for name in ("project", "request_id", "run_id", "worker_arn", "function_arn", "alias")}
    grant.update(operation_id=operation_id, attempt_id=attempt_id, predecessor_version="1",
                 predecessor_revision="prior", candidate_version="2", candidate_sha256="e" * 64,
                 issued_at=epoch() - 30, expires_at=epoch() + 90)
    grant.update(overrides)
    return {"payload": json.dumps(grant, sort_keys=True, separators=(",", ":")), "signature": SIGNATURE}


class AuthorizationTest(unittest.TestCase):
    def test_matching_grant_required_even_with_valid_signature(self):
        operation_id, attempt_id = str(uuid4()), str(uuid4())
        canary = Canary(CONFIG, None, lambda *_: True, None, None)
        self.assertEqual(canary.authorize(operation_id, signed(operation_id, attempt_id))["attempt_id"], attempt_id)
        for wrong in ({"function_arn": PREFIX + "other"}, {"worker_arn": PREFIX + "worker:4"},
                      {"expires_at": epoch() - 1}, {"candidate_version": "1"}, {"project": "other"}):
            with self.subTest(wrong=wrong), self.assertRaisesRegex(OperationError, "invalid_canary_grant"):
                canary.authorize(operation_id, signed(operation_id, attempt_id, **wrong))
        canary.verify = lambda *_: False
        with self.assertRaisesRegex(OperationError, "invalid_canary_signature"):
            canary.authorize(operation_id, signed(operation_id, attempt_id))

    def test_configuration_requires_immutable_worker(self):
        env = {"BEACON_ACCOUNT": ACCOUNT, "AWS_REGION": REGION, "BEACON_CANARY_CONFIG": json.dumps(CONFIG)}
        self.assertEqual(config_from_env(env)["worker_arn"], CONFIG["worker_arn"])
        env["BEACON_CANARY_CONFIG"] = json.dumps(CONFIG | {"worker_arn": PREFIX + "worker:live"})
        with self.assertRaises(ValueError):
            config_from_env(env)
        self.assertIsNone(config_from_env({}))


@unittest.skipUnless(os.getenv("BEACON_CANARY_TEST_PORT"), "requires an isolated PostgreSQL fixture")
class PostgresCanaryTest(unittest.TestCase):
    def setUp(self):
        port = int(os.environ["BEACON_CANARY_TEST_PORT"])
        self.database = Postgres(f"postgresql://postgres:fixture@127.0.0.1:{port}/beacon_canary_test")
        with self.database.transaction() as run:
            run("TRUNCATE beacon_local.operations CASCADE")
        settings = SimpleNamespace(project=CONFIG["project"], poll_seconds=30, bake_seconds=30,
                                   max_observation_gap_seconds=60, claim_seconds=10,
                                   legacy_admission_guard_enabled=False)
        self.operations = Operations(self.database, settings)
        _, snapshot = self.operations.submit(CONFIG["request_id"], "sha256:" + "e" * 64)
        self.operation = snapshot["operation_id"]
        self.approval = signed(self.operation, snapshot["attempt_id"])
        self.wakes = []
        self.spends = {}
        self.canary = Canary(CONFIG, self.operations, lambda *_: True, self.consume, self.wakes.append)

    def consume(self, step, document):
        if step in self.spends:
            raise OperationError(409, "canary_authority_spent")
        self.spends[step] = document

    def test_wake_claim_and_report_are_single_use(self):
        def wake():
            try:
                self.canary.wake(self.operation, self.approval, "owner")
                return True
            except OperationError as error:
                self.assertEqual(error.status, 409)
                return False

        with ThreadPoolExecutor(max_workers=2) as pool:
            self.assertEqual(sorted(pool.map(lambda _: wake(), (1, 2))), [False, True])
        self.assertEqual(len(self.wakes), 1)
        self.assertEqual(self.operations.lookup(self.operation)["hold_reason"], "canary_reconciliation_required")
        with self.assertRaisesRegex(OperationError, "canary_unavailable"):
            self.canary.claim(self.operation, {"token": "1" * 64}, ACTOR)
        report = {"token": self.wakes[0]["token"], "provider_revision": "candidate",
                  "worker_request_id": "worker-request", "provider_request_id": "provider-request"}
        with self.assertRaisesRegex(OperationError, "canary_unclaimed"):
            self.canary.report(self.operation, report, ACTOR)
        self.assertEqual(self.canary.claim(self.operation, {"token": report["token"]}, ACTOR), self.approval)
        with self.assertRaisesRegex(OperationError, "canary_claim_spent"):
            self.canary.claim(self.operation, {"token": report["token"]}, ACTOR)
        with self.assertRaisesRegex(OperationError, "canary_unclaimed"):
            self.canary.report(self.operation, report, "other")
        self.canary.report(self.operation, report, ACTOR)
        self.assertEqual(self.operations.lookup(self.operation)["status"], "completed")
        with self.assertRaisesRegex(OperationError, "canary_unavailable"):
            self.canary.report(self.operation, report, ACTOR)
        events = self.operations.events(self.operation)
        self.assertEqual([event["type"] for event in events],
                         ["admitted", "canary_wake_reserved", "canary_claimed", "canary_completed"])
        self.assertNotIn(report["token"], json.dumps(events))

    def test_spent_fence_survives_absent_database_record(self):
        self.spends["wake"] = {}
        with self.assertRaisesRegex(OperationError, "canary_authority_spent"):
            self.canary.wake(self.operation, self.approval, "owner")
        self.assertEqual(self.operations.lookup(self.operation)["status"], "admitted")
        self.assertEqual(self.wakes, [])

    def test_lost_transport_holds_without_retry(self):
        def lost(event):
            self.wakes.append(event)
            raise OperationError(503, "canary_reconciliation_required")

        self.canary.invoke = lost
        with self.assertRaisesRegex(OperationError, "canary_reconciliation_required"):
            self.canary.wake(self.operation, self.approval, "owner")
        self.assertEqual(self.operations.lookup(self.operation)["hold_reason"], "canary_reconciliation_required")
        with self.assertRaisesRegex(OperationError, "canary_admission_mismatch"):
            self.canary.wake(self.operation, self.approval, "owner")
        self.assertEqual(len(self.wakes), 1)
