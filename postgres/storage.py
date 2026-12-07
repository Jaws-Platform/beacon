"""Permanent task storage fence and immutable WAL archive."""

import hashlib
import json
import os
import re
import sys
from pathlib import Path
from urllib.request import ProxyHandler, build_opener

import boto3
from botocore.exceptions import ClientError


def put_once(client, bucket, key, payload, *, retry=False):
    digest = hashlib.sha256(payload).hexdigest()
    locator = dict(Bucket=bucket, Key=key, ExpectedBucketOwner=os.environ["BEACON_ACCOUNT"])
    try:
        result = client.put_object(**locator, Body=payload, IfNoneMatch="*", Metadata={"sha256": digest},
                                   ServerSideEncryption="AES256")
        if not result.get("VersionId") or result["VersionId"] == "null":
            raise RuntimeError("The storage bucket must have versioning enabled")
    except ClientError as error:
        if not retry or error.response["ResponseMetadata"]["HTTPStatusCode"] != 412:
            raise
        existing = client.head_object(**locator)
        if existing.get("VersionId") in (None, "null") or existing.get("Metadata", {}).get("sha256") != digest:
            raise RuntimeError("Existing archived WAL has a different checksum or no version") from error


def task_identity():
    metadata = os.environ["ECS_CONTAINER_METADATA_URI_V4"]
    if not re.fullmatch(r"http://169\.254\.170\.2/v4/[A-Za-z0-9-]+", metadata):
        raise RuntimeError("Expected the Fargate task metadata endpoint")
    with build_opener(ProxyHandler({})).open(metadata + "/task", timeout=3) as response:
        return json.load(response)["TaskARN"]


def main(args):
    client = boto3.client("s3")
    installation = os.environ["BEACON_INSTALLATION"]
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,47}", installation):
        raise ValueError("Invalid Beacon installation identifier")
    if args == ["claim"]:
        payload = json.dumps({"installation": installation, "task": task_identity()}).encode()
        put_once(client, os.environ["BEACON_FENCE_BUCKET"], f"{installation}/writer.json", payload)
    elif len(args) == 3 and args[0] == "archive" and re.fullmatch(
        r"(?:[0-9A-F]{24}(?:\.[0-9A-F]{8}\.backup)?|[0-9A-F]{8}\.history)", args[2]
    ):
        put_once(client, os.environ["BEACON_BACKUP_BUCKET"], f"{installation}/wal/{args[2]}",
                 Path(args[1]).read_bytes(), retry=True)
    else:
        raise ValueError("Expected claim or archive PATH WALFILE")


if __name__ == "__main__":
    main(sys.argv[1:])
