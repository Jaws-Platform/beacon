import base64
import hashlib
import json
import unittest
from contextlib import nullcontext
from unittest.mock import Mock

from local_operations import Operations, PUBLIC_FIELDS, OperationError


class PromotionStatusTest(unittest.TestCase):
    def setUp(self):
        self.ops = Operations.__new__(Operations)
        self.ops.project = "example"
        self.run = Mock()
        self.ops.database = Mock()
        self.ops.database.transaction.return_value = nullcontext(self.run)
        self.row = dict.fromkeys(PUBLIC_FIELDS)
        self.row.update(project="example", operation_id="operation", status="completed")

    def test_scoped_latest_promotion_only(self):
        for state, phase, outcome in (("active", "forward", "claimed"), ("held", "recovery", "failed"),
                                      ("recovered", "recovery", "passed"), ("promoted", "forward", "passed")):
            with self.subTest(state=state):
                detail = dict(state=state, phase=phase, outcome=outcome, version=32,
                              execution_id="current", forward_execution_id="first", due_at=None,
                              evidence_digest="evidence")
                event = dict(detail, envelope=dict(payload=base64.b64encode(b"sample").decode(),
                                                  signature="private"), retry={"b": 2, "a": 1},
                             internal="x" * 1100000)
                self.run.side_effect = [[self.row], [{"detail": json.dumps(event)}]]
                result = self.ops.lookup("operation")
                sql, project, operation = self.run.call_args.args
                self.assertEqual((project, operation), ("example", "operation"))
                self.assertIn("project = $1 AND operation_id = $2 AND type = 'promotion_execution_state'", sql)
                self.assertIn("ORDER BY sequence DESC LIMIT 1", sql)
                detail["payload_sha256"] = hashlib.sha256(b"sample").hexdigest()
                detail["retry_sha256"] = hashlib.sha256(b'{"a":1,"b":2}').hexdigest()
                self.assertEqual(result, dict(self.row, promotion=detail))
                self.assertLess(len(json.dumps(result)), 2048)

    def test_unchanged_without_promotion(self):
        self.run.side_effect = [[self.row], []]
        self.assertEqual(self.ops.lookup("operation"), self.row)

    def test_missing_operation_stops_before_history(self):
        self.run.return_value = []
        with self.assertRaises(OperationError):
            self.ops.lookup("missing")
        self.run.assert_called_once()
