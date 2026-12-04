"""DynamoDB Local fixtures and an in-network Lambda Invoke endpoint for the restart test."""

import json
import os
import sys
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import unquote

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError, ConnectionError


WORKERS = json.loads(os.environ["PROJECT_WORKERS"])
PROJECT_BY_ARN = {arn: project for project, arn in WORKERS.items()}
RELEASES = {"aster": "release-17", "cirrus": "release-42"}
DDB = boto3.resource(
    "dynamodb",
    endpoint_url="http://dynamodb:8000",
    config=Config(connect_timeout=2, read_timeout=5, retries={"total_max_attempts": 1}),
)
TABLE = DDB.Table(os.environ["RELEASE_TABLE"])


def seed():
    deadline = time.monotonic() + 60
    while True:
        try:
            DDB.create_table(
                TableName=TABLE.name,
                KeySchema=[
                    {"AttributeName": "project", "KeyType": "HASH"},
                    {"AttributeName": "release_id", "KeyType": "RANGE"},
                ],
                AttributeDefinitions=[
                    {"AttributeName": key, "AttributeType": "S"} for key in ("project", "release_id")
                ],
                BillingMode="PAY_PER_REQUEST",
            )
            break
        except ConnectionError:
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.5)
    TABLE.wait_until_exists()
    for project, attempt in [("aster", "attempt-3"), ("cirrus", "attempt-1")]:
        TABLE.put_item(Item={
            "project": project,
            "release_id": RELEASES[project],
            "current_attempt": attempt,
            "next_check_at": int(time.time()) + 86400,
        })


def snapshot():
    return {
        project: TABLE.get_item(
            Key={"project": project, "release_id": release}, ConsistentRead=True
        )["Item"]
        for project, release in RELEASES.items()
    }


def worker(arn, payload):
    project = PROJECT_BY_ARN[arn]
    if set(payload) != {"project", "release_id"} or payload["project"] != project:
        raise ValueError("Wake does not match the invoked worker's project")
    key = {"project": project, "release_id": payload["release_id"]}
    row = TABLE.get_item(Key=key, ConsistentRead=True)["Item"]
    attempt = row["current_attempt"]
    try:
        # This local fixture models a deployment with a durable counter and its
        # attempt receipt in one write. A real provider has a separate outcome.
        TABLE.update_item(
            Key=key,
            ConditionExpression=(
                "current_attempt = :attempt AND next_check_at <= :now "
                "AND attribute_not_exists(simulated_deployed_attempt)"
            ),
            UpdateExpression=(
                "SET simulated_deployed_attempt = :attempt REMOVE next_check_at "
                "ADD simulated_deployments :one"
            ),
            ExpressionAttributeValues={":attempt": attempt, ":now": int(time.time()), ":one": 1},
        )
        return attempt, "deployed"
    except ClientError as exc:
        if exc.response["Error"]["Code"] != "ConditionalCheckFailedException":
            raise
        recorded = TABLE.get_item(Key=key, ConsistentRead=True)["Item"]
        if recorded["current_attempt"] != attempt or recorded.get("simulated_deployed_attempt") != attempt:
            raise
        return attempt, "duplicate"


class LambdaEndpoint(BaseHTTPRequestHandler):
    def do_POST(self):
        receipt = {"path": self.path}
        try:
            prefix = "/2015-03-31/functions/"
            suffix = "/invocations"
            if not self.path.startswith(prefix) or not self.path.endswith(suffix):
                raise ValueError("Unexpected Lambda operation")
            arn = unquote(self.path[len(prefix):-len(suffix)])
            invocation_type = self.headers["X-Amz-Invocation-Type"]
            if invocation_type != "Event":
                raise ValueError("Expected asynchronous Invoke")
            body = self.rfile.read(int(self.headers["Content-Length"])).decode()
            payload = json.loads(body)
            receipt = {"arn": arn, "type": invocation_type, "body": body}
            receipt["attempt"], receipt["outcome"] = worker(arn, payload)
            status = 202
        except Exception as exc:
            receipt["error"] = str(exc)
            status = 400
        print("invoke " + json.dumps(receipt), flush=True)
        self.send_response(status)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def log_message(self, *_args):
        pass


def run():
    command = sys.argv[1]
    if command == "serve":
        seed()
        with HTTPServer(("", 8080), LambdaEndpoint) as server:
            print("fixture ready", flush=True)
            server.serve_forever()
    elif command == "arm":
        # Simulate the worker scheduling its next check while Beacon is between
        # polls. The deadline stays fixed from before shutdown through restart.
        TABLE.update_item(
            Key={"project": "aster", "release_id": RELEASES["aster"]},
            UpdateExpression="SET next_check_at = :due",
            ExpressionAttributeValues={":due": int(time.time()) + 10},
        )
    elif command == "wait-overdue":
        rows = snapshot()
        due = int(rows["aster"]["next_check_at"])
        now = time.time()
        assert now < due, "First check became due before shutdown finished"
        time.sleep(due - now + 0.1)
        assert due < time.time() < rows["cirrus"]["next_check_at"]
        assert rows == snapshot(), "A release changed while Beacon was down"
        print(json.dumps(rows, default=int))
    elif command == "snapshot":
        print(json.dumps(snapshot(), default=int))
    elif command == "redeliver":
        arn, body = sys.argv[2:]
        client = boto3.client("lambda", endpoint_url="http://fake-lambda:8080")
        response = client.invoke(FunctionName=arn, InvocationType="Event", Payload=body.encode())
        assert response["StatusCode"] == 202
    else:
        raise ValueError(command)


if __name__ == "__main__":
    run()
