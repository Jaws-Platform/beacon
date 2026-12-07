"""Poll enrolled release partitions and wake their project workers."""

import json
import logging
import math
import os
import re
import signal
import threading
import time
from contextlib import closing
from dataclasses import dataclass

LOG = logging.getLogger("beacon")
WORKER_ARN = re.compile(r"arn:[a-z0-9-]+:lambda:[a-z0-9-]+:[0-9]{12}:function:[A-Za-z0-9_-]{1,64}")


@dataclass(frozen=True)
class Settings:
    table: str
    workers: dict[str, str]
    poll_seconds: float

    @classmethod
    def from_env(cls, env):
        table = env.get("RELEASE_TABLE", "")
        if not table.strip():
            raise ValueError("RELEASE_TABLE is required")
        try:
            workers = json.loads(env.get("PROJECT_WORKERS", ""))
        except ValueError as error:
            raise ValueError("PROJECT_WORKERS must contain a JSON object") from error
        if not isinstance(workers, dict) or not workers:
            raise ValueError("PROJECT_WORKERS must map at least one project to a worker")
        for project, arn in workers.items():
            if not project or not isinstance(arn, str) or not WORKER_ARN.fullmatch(arn):
                raise ValueError("PROJECT_WORKERS requires project names and full worker function ARNs")
        if len(set(workers.values())) != len(workers):
            raise ValueError("PROJECT_WORKERS must assign a distinct worker to each project")
        try:
            seconds = float(env.get("BEACON_POLL_SECONDS", "30"))
        except ValueError as error:
            raise ValueError("BEACON_POLL_SECONDS must be numeric") from error
        if not math.isfinite(seconds) or not 0 < seconds <= threading.TIMEOUT_MAX:
            raise ValueError("BEACON_POLL_SECONDS must be a positive finite sleep interval")
        return cls(table, workers, seconds)


def poll(settings, dynamodb, functions, cutoff, stop):
    """Use one cutoff for the entire pass, including all pages of each query."""
    from botocore.exceptions import BotoCoreError, ClientError

    for project, worker in settings.workers.items():
        query = {
            "TableName": settings.table,
            "KeyConditionExpression": "#project = :project",
            "FilterExpression": "#due <= :cutoff",
            "ProjectionExpression": "release_id",
            "ExpressionAttributeNames": {"#project": "project", "#due": "next_check_at"},
            "ExpressionAttributeValues": {":project": {"S": project}, ":cutoff": {"N": str(cutoff)}},
        }
        while not stop.is_set():
            try:
                page = dynamodb.query(**query)
            except (ClientError, BotoCoreError) as error:
                LOG.error("query failed project=%s error=%s", project, error)
                break
            for item in page["Items"]:
                if stop.is_set():
                    return
                release = item["release_id"]["S"]
                try:
                    response = functions.invoke(
                        FunctionName=worker,
                        InvocationType="Event",
                        Payload=json.dumps({"project": project, "release_id": release}).encode(),
                    )
                except (ClientError, BotoCoreError) as error:
                    LOG.error("wake failed project=%s release_id=%s error=%s", project, release, error)
                    continue
                if "Payload" in response:
                    response["Payload"].close()
                if response["StatusCode"] != 202:
                    LOG.error(
                        "unexpected invoke status=%s project=%s release_id=%s",
                        response["StatusCode"], project, release,
                    )
            # DynamoDB can return an empty filtered page with more records to read.
            if not page.get("LastEvaluatedKey"):
                break
            query["ExclusiveStartKey"] = page["LastEvaluatedKey"]


def main():
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    mode = os.getenv("BEACON_MODE", "dynamodb")
    if mode == "local-api":
        from local_api import main as run_local_api

        return run_local_api(os.environ)
    if mode == "private-api-paused":
        from private_api import main as run_private_api

        return run_private_api(os.environ)
    if mode != "dynamodb":
        raise SystemExit("BEACON_MODE must be dynamodb, local-api, or private-api-paused")

    import boto3
    from botocore.config import Config

    try:
        settings = Settings.from_env(os.environ)
    except ValueError as error:
        raise SystemExit(str(error)) from error
    stop = threading.Event()
    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, lambda *_: stop.set())

    session = boto3.Session(region_name=os.environ.get("AWS_REGION"))
    config = Config(
        # Core grants Query on the table. Region and SDK defaults resolve the endpoint.
        endpoint_discovery_enabled=False,
        connect_timeout=3,
        read_timeout=5,
        retries={"mode": "standard", "total_max_attempts": 2},
    )
    with (
        closing(session.client("dynamodb", config=config)) as dynamodb,
        closing(session.client("lambda", config=config)) as functions,
    ):
        while not stop.is_set():
            poll(settings, dynamodb, functions, int(time.time()), stop)
            if not stop.is_set():
                LOG.info("poll complete")
                stop.wait(settings.poll_seconds)


if __name__ == "__main__":
    main()
