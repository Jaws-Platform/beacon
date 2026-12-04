"""Run the Beacon image, DynamoDB Local and a fake Lambda in an isolated Docker network."""

import json
import subprocess
import time
import uuid
from contextlib import ExitStack
from pathlib import Path


IMAGE = "jaws-beacon:local"
DYNAMODB = "amazon/dynamodb-local:3.3.0"
FIXTURE = Path(__file__).with_name("fixture.py").resolve()
WORKERS = {
    project: f"arn:aws:lambda:us-east-1:111122223333:function:{project}-release"
    for project in ("aster", "cirrus")
}
ENV = {
    "AWS_DEFAULT_REGION": "us-east-1",
    "AWS_REGION": "us-east-1",
    "AWS_ACCESS_KEY_ID": "local",
    "AWS_SECRET_ACCESS_KEY": "local",
    "AWS_EC2_METADATA_DISABLED": "true",
    "AWS_ENDPOINT_URL_DYNAMODB": "http://dynamodb:8000",
    "AWS_ENDPOINT_URL_LAMBDA": "http://fake-lambda:8080",
    "RELEASE_TABLE": "beacon-releases",
    "PROJECT_WORKERS": json.dumps(WORKERS),
    # A completed poll within the test timeout must be a startup poll.
    "BEACON_POLL_SECONDS": "3600",
}


def docker(*args):
    result = subprocess.run(
        ["docker", *args], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=120
    )
    if result.returncode:
        raise RuntimeError(f"docker {args[0]} failed ({result.returncode})\n{result.stdout}")
    return result.stdout.strip()


def wait_for_log(container, marker):
    deadline = time.monotonic() + 75
    while True:
        logs = docker("logs", container)
        if marker in logs:
            return
        if time.monotonic() > deadline or docker("inspect", "-f", "{{.State.Running}}", container) != "true":
            raise RuntimeError(f"Waiting for {marker!r} in {container}\n{logs}")
        time.sleep(0.25)


def invocations(container):
    return [
        json.loads(line.removeprefix("invoke "))
        for line in docker("logs", container).splitlines() if line.startswith("invoke ")
    ]


def main():
    if not __debug__:
        raise RuntimeError("Run the acceptance test with Python assertions enabled")
    image_id, platform = docker("image", "inspect", "-f", "{{.Id}} {{.Os}}/{{.Architecture}}", IMAGE).split()
    assert platform == "linux/amd64", f"Expected a Linux x86_64 Beacon image, found {platform}"
    print(f"Testing {platform} controller image {image_id}", flush=True)
    network = "beacon-restart-" + uuid.uuid4().hex[:12]
    env_args = [arg for key, value in ENV.items() for arg in ("-e", f"{key}={value}")]
    with ExitStack() as cleanup:
        docker("network", "create", "--internal", network)
        cleanup.callback(docker, "network", "rm", network)

        def start(name, *args):
            container = f"{network}-{name}"
            docker("create", "--network", network, "--name", container, "--network-alias", name, *args)
            cleanup.callback(docker, "rm", "-f", container)
            docker("start", container)
            return container

        start("dynamodb", DYNAMODB, "-jar", "DynamoDBLocal.jar", "-dbPath", "/tmp", "-sharedDb")
        fake = start(
            "fake-lambda", "--platform", "linux/amd64", *env_args, "--mount",
            f"type=bind,source={FIXTURE},target=/fixture.py,readonly",
            "--entrypoint", "python", image_id, "/fixture.py", "serve",
        )
        wait_for_log(fake, "fixture ready")

        def fixture(*args):
            return docker("exec", fake, "python", "/fixture.py", *args)

        def start_beacon(name):
            # No entrypoint or command override: run the image exactly as ECS does.
            controller = start(name, "--platform", "linux/amd64", *env_args, image_id)
            wait_for_log(controller, "poll complete")
            logs = docker("logs", controller)
            assert "ERROR " not in logs, logs
            return controller

        initial = start_beacon("initial")
        assert invocations(fake) == [], "Beacon woke a worker before either check was due"
        fixture("arm")
        docker("stop", "-t", "5", initial)
        assert docker("inspect", "-f", "{{.State.ExitCode}}", initial) == "0", "Ungraceful stop"
        before = json.loads(fixture("wait-overdue"))
        assert invocations(fake) == [], "Worker woke before restart"
        print("Stopped Beacon before the deadline. With Beacon down, only aster became overdue.", flush=True)

        restarted = start_beacon("replacement")
        received = invocations(fake)
        assert len(received) == 1, received
        first = received[0]
        assert first["arn"] == WORKERS["aster"] and first["type"] == "Event", first
        assert json.loads(first["body"]) == {"project": "aster", "release_id": "release-17"}, first
        assert first["attempt"] == before["aster"]["current_attempt"] == "attempt-3", first
        assert first["outcome"] == "deployed", first

        # Redeliver the captured function ARN and exact body through the same
        # Invoke API, as can happen after a successful asynchronous handoff.
        fixture("redeliver", first["arn"], first["body"])
        docker("stop", "-t", "5", restarted)
        received = invocations(fake)
        assert received == [first, {**first, "outcome": "duplicate"}], received
        after = json.loads(fixture("snapshot"))
        expected = before["aster"].copy()
        del expected["next_check_at"]
        expected.update(simulated_deployed_attempt="attempt-3", simulated_deployments=1)
        assert after["aster"] == expected, after["aster"]
        assert after["cirrus"] == before["cirrus"], after["cirrus"]
        for event in received:
            print(f"{event['type']} {event['arn']} {event['body']} {event['attempt']} {event['outcome']}")
        print("PASS: aster 2 deliveries, 1 simulated deployment; cirrus 0 deliveries, 0 deployments.")


if __name__ == "__main__":
    main()
