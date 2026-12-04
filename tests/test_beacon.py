import json
import threading
import unittest
from unittest.mock import Mock

from botocore.exceptions import EndpointConnectionError

from beacon import Settings, poll


WORKER_A = "arn:aws:lambda:us-west-2:111122223333:function:almanac-worker"
WORKER_B = "arn:aws:lambda:us-west-2:111122223333:function:sundial-worker"


class SettingsTests(unittest.TestCase):
    def test_core_environment(self):
        workers = {"Almanac.2_A-B": WORKER_A, "sundial": WORKER_B}
        settings = Settings.from_env({"RELEASE_TABLE": "releases", "PROJECT_WORKERS": json.dumps(workers)})
        self.assertEqual(settings, Settings("releases", workers, 30))

    def test_reject_invalid_worker_bindings(self):
        for value in ["", "[]", "{}", '{"a":"foo"}', json.dumps({"a": WORKER_A, "b": WORKER_A})]:
            with self.subTest(value=value), self.assertRaises(ValueError):
                Settings.from_env({"RELEASE_TABLE": "releases", "PROJECT_WORKERS": value})

    def test_reject_unusable_poll_intervals(self):
        for value in ["-1", "0", "NaN", "inf", "slow"]:
            with self.subTest(value=value), self.assertRaises(ValueError):
                Settings.from_env({
                    "RELEASE_TABLE": "releases",
                    "PROJECT_WORKERS": json.dumps({"almanac": WORKER_A}),
                    "BEACON_POLL_SECONDS": value,
                })


class PollTests(unittest.TestCase):
    def setUp(self):
        self.settings = Settings("releases", {"almanac": WORKER_A, "sundial": WORKER_B}, 30)
        self.dynamodb = Mock(spec=["query"])
        self.functions = Mock(spec=["invoke"])
        self.functions.invoke.return_value = {"StatusCode": 202}
        self.stop = threading.Event()

    def test_continue_past_empty_filtered_page_and_reset_cursor_for_next_project(self):
        cursor = {"project": {"S": "almanac"}, "release_id": {"S": "first-page-end"}}
        self.dynamodb.query.side_effect = [
            {"Items": [], "LastEvaluatedKey": cursor},
            {"Items": [{"release_id": {"S": "almanac-17"}}]},
            {"Items": []},
        ]
        poll(self.settings, self.dynamodb, self.functions, 537, self.stop)
        first, second, third = [call.kwargs for call in self.dynamodb.query.call_args_list]
        self.assertEqual(second, {**first, "ExclusiveStartKey": cursor})
        self.assertNotIn("ExclusiveStartKey", third)
        for request, project in [(first, "almanac"), (third, "sundial")]:
            self.assertEqual(request["TableName"], "releases")
            self.assertNotIn("IndexName", request)
            self.assertEqual(request["KeyConditionExpression"], "#project = :project")
            self.assertEqual(request["FilterExpression"], "#due <= :cutoff")
            self.assertEqual(request["ExpressionAttributeNames"], {"#project": "project", "#due": "next_check_at"})
            self.assertEqual(request["ExpressionAttributeValues"], {":project": {"S": project}, ":cutoff": {"N": "537"}})
        self.functions.invoke.assert_called_once()
        wake = self.functions.invoke.call_args.kwargs
        self.assertEqual(wake["FunctionName"], WORKER_A)
        self.assertEqual(wake["InvocationType"], "Event")
        self.assertEqual(json.loads(wake["Payload"]), {"project": "almanac", "release_id": "almanac-17"})

    def test_a_failed_partition_or_invocation_does_not_block_later_releases(self):
        failure = EndpointConnectionError(endpoint_url="http://local.invalid")
        self.dynamodb.query.side_effect = [
            failure,
            {"Items": [{"release_id": {"S": "release-1"}}, {"release_id": {"S": "release-2"}}]},
        ]
        self.functions.invoke.side_effect = [failure, {"StatusCode": 202}]
        with self.assertLogs("beacon", level="ERROR") as logs:
            poll(self.settings, self.dynamodb, self.functions, 537, self.stop)
        self.assertEqual(len(logs.records), 2)
        wakes = [call.kwargs for call in self.functions.invoke.call_args_list]
        self.assertEqual([wake["FunctionName"] for wake in wakes], [WORKER_B, WORKER_B])
        self.assertEqual([json.loads(wake["Payload"])["release_id"] for wake in wakes], ["release-1", "release-2"])
