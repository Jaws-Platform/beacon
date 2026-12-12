import base64
import json
import unittest
from unittest.mock import Mock
from uuid import uuid4

from private_promotion import OperationError, Promotion, Route, check_retry, load_routes, retry_id, utc


def envelope(fields):
    return dict(payload=base64.b64encode(json.dumps(fields).encode()).decode(),
                signature=base64.b64encode(bytes(64)).decode())


class RetryTest(unittest.TestCase):
    def setUp(self):
        self.ops = Mock(project="sample")
        self.run = Mock(return_value=[])
        before = dict(project="sample", operation_id=str(uuid4()), approval_id=str(uuid4()),
                      approved_at="2026-05-01T09:00:00Z", execute_before="2026-05-01T11:00:00Z",
                      recover_before="2026-05-01T12:00:00Z", digest="sha256:" + "1"*64,
                      held_policy_digest="sha256:" + "2"*64, policy_evidence_digest="sha256:" + "3"*64,
                      execution_binding_digest="sha256:" + "4"*64)
        self.retry = dict(previous_approval_id=before["approval_id"], version=11,
                          forward_execution_id=str(uuid4()), recovery_execution_id=str(uuid4()),
                          reconciliation_digest="sha256:" + "5"*64)
        self.previous = dict(envelope=envelope(before), state="held", phase="recovery", outcome="failed",
                             version=11, execution_id=self.retry["recovery_execution_id"],
                             forward_execution_id=self.retry["forward_execution_id"], due_at=None)
        self.approval = dict(before, approved_at="2026-05-01T10:00:00Z",
                             execution_binding_digest="sha256:" + "6"*64)
        self.approval["approval_id"] = retry_id(self.approval, self.retry)
        self.route = Route(self.approval, envelope(self.approval),
                           "arn:aws:lambda:us-east-1:111111111111:function:example:2", "worker", self.retry)
        self.p = Promotion(self.ops, self.route, lambda: utc("2026-05-01T10:01:00Z"))
        self.p.read = Mock(return_value=self.previous)
        self.p.write = Mock()

    def test_parse(self):
        entry = dict(self.route.envelope, retry=self.retry, worker_arn=self.route.worker_arn)
        held = [dict(project="sample", operation_id=self.route.operation, digest=self.approval["digest"],
                     policy_digest=self.approval["held_policy_digest"])]

        def parse():
            return load_routes(json.dumps({"sample": entry}), {"sample": {"worker": ["worker"]}}, held, "us-east-1")

        self.assertEqual(parse()["sample"], self.route)
        entry["retry"] = dict(self.retry, reconciliation_digest="sha256:" + "7"*64)
        with self.assertRaises(ValueError):
            parse()

    def test_append_once_and_reject_prior_wake(self):
        self.p.enroll(self.run)
        state = self.p.write.call_args.args[1]
        self.assertEqual((state["phase"], state["version"], state["execution_id"]), ("forward", 0, ""))
        self.assertTrue(self.p.is_due(state))
        old = Promotion(self.ops, Route({}, self.previous["envelope"], "", ""))
        self.assertFalse(old.is_due(state))
        self.p.read.return_value = state
        self.p.enroll(self.run)
        self.p.write.assert_called_once()
        self.assertEqual(self.previous["state"], "held")

    def test_only_the_exact_held_recovery(self):
        for change in (dict(state="active"), dict(phase="forward"), dict(version=12), dict(outcome="unknown"),
                       dict(due_at="later"), dict(execution_id=str(uuid4())), dict(forward_execution_id="")):
            self.p.read.return_value = dict(self.previous, **change)
            with self.subTest(change=change), self.assertRaises(OperationError):
                self.p.enroll(self.run)
        self.p.read.return_value = None
        with self.assertRaises(OperationError):
            self.p.enroll(self.run)
        self.p.write.assert_not_called()

    def test_bad_reference_and_binding(self):
        for change in (dict(version=True), dict(previous_approval_id=None), dict(extra=1)):
            with self.assertRaises(ValueError):
                check_retry(self.approval, dict(self.retry, **change))
        for change in (dict(execution_binding_digest="sha256:" + "4"*64), dict(digest="sha256:" + "7"*64),
                       dict(approved_at="2026-05-01T08:00:00Z")):
            candidate = dict(self.approval, **change)
            candidate["approval_id"] = retry_id(candidate, self.retry)
            route = Route(candidate, envelope(candidate), "", "", self.retry)
            self.assertFalse(Promotion(self.ops, route).matches_recovery(self.previous, self.retry))

    def test_other_pending_work_blocks_retry(self):
        for replies in (([], [1]), ([], [], [1])):
            self.run.side_effect = replies
            with self.assertRaises(OperationError):
                self.p.enroll(self.run)
        self.p.write.assert_not_called()
