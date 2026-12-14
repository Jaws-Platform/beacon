"""One host: the real adapter, with the adapter's own stand-in for Docker, AWS and the bot.

Prepares the host as the adapter's fixture does, starts the bot on image a, and
then runs the documents that the stand-in for Systems Manager hands over.
"""

import http.server
import json
import os
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path

ARTIFACTS = Path("/artifacts")
HOME = Path("/opt/braveheart-governed/v3")
OFFLINE = os.environ["STAGE"] == "dev"
REPOSITORY = os.environ["REPOSITORY"]
SEED = REPOSITORY + "@sha256:" + "a" * 64
CONFIG = {
    "AWS_REGION": "us-east-1", "IMAGE_REPOSITORY": REPOSITORY, "INSTANCE_ID": os.environ["INSTANCE"], "BOT_NAME": "FixtureBot",
    "RECORDS_BUCKET": "dev-fixture-records", "RECORDS_PREFIX": "records/", "RECORDS_CONTAINER_PATH": "/opt/lichess-bot/game_records",
    "CONTAINER_ENV": "LICHESS_ENABLED=false" if OFFLINE else "", "SECRET_PARAMETERS": "LICHESS_TOKEN=/dev-fixture/lichess-token",
    "LOG_GROUP": "/dev-fixture/bot", "DRAIN_SECONDS": os.environ["DRAIN_SECONDS"], "STOP_SIGNAL": "SIGINT", "STOP_POLL_SECONDS": "0.05", "HEALTH_SECONDS": "1",
    "HEALTH_LOG_PATTERN": "Braveheart offline service ready" if OFFLINE else "awaiting challenges",
}
# What the rehearsal needs beyond the adapter's fixture. Each text must be there once.
CHANGES = {
    'REPO = "111111111111.dkr.ecr.us-east-1.amazonaws.com/lichess-bot"': f'REPO = "{REPOSITORY}"',
    'if container["image"].endswith("d" * 64):':
        'if container["image"].endswith("d" * 64) or (ROOT / "cannot-start").exists() and container["image"][-1] in (ROOT / "cannot-start").read_text():',
    '        os.kill(container["pid"], signal.SIGINT)':
        '        emit("stop-signal", image=container["image"])\n        os.kill(container["pid"], signal.SIGINT)',
}


def prepare():
    for folder in (Path("/fixture-state"), Path("/etc/braveheart-governed")):
        folder.mkdir(mode=0o700)
    binaries = Path("/fixture-bin")
    binaries.mkdir()
    HOME.mkdir(parents=True)
    for name in ("adapter.py", "container-records-sync.py"):
        shutil.copy(ARTIFACTS / name, HOME)
    backend = (ARTIFACTS / "backend.py").read_text()
    for old, new in CHANGES.items():
        assert backend.count(old) == 1, old
        backend = backend.replace(old, new)
    (binaries / "backend").write_text(backend)
    (binaries / "backend").chmod(0o755)
    for link in (binaries / "docker", binaries / "aws", Path("/usr/bin/systemd-run")):
        link.symlink_to(binaries / "backend")
    if not Path("/usr/bin/python3").exists():
        Path("/usr/bin/python3").symlink_to("/usr/local/bin/python3")
    config = dict(CONFIG)
    if OFFLINE:
        config["CHECK_FALLBACK"] = json.dumps({"sha256:" + "a" * 64: '["python","/opt/legacy_bot.py","smoke"]'})
    Path("/etc/braveheart-governed/config.env").write_text("".join(f"{key}='{value}'\n" for key, value in config.items()))
    os.environ["PATH"] = f"{binaries}:{os.environ['PATH']}"
    subprocess.Popen([sys.executable, "-B", str(binaries / "backend"), "serve"])
    while not Path("/var/run/docker.sock").exists():
        time.sleep(0.05)
    subprocess.run([sys.executable, str(HOME / "adapter.py"), "initialize", "seed", SEED], check=True, stdout=subprocess.DEVNULL)


class Agent(http.server.BaseHTTPRequestHandler):
    """Runs a document as the SSM agent does: its parameters become environment variables."""

    def log_message(self, *_args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        document, values = request["document"], request["values"]
        step, = document["mainSteps"]
        for name, value in values.items():
            declared = document["parameters"][name]
            assert declared["interpolationType"] == "ENV_VAR" and re.fullmatch(declared["allowedPattern"], value)
        shell = "\n".join(step["inputs"]["runCommand"])
        environment = os.environ | {"SSM_" + name: value for name, value in values.items()}
        done = subprocess.run(["/bin/sh", "-c", shell], env=environment, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        if done.stderr:
            print(done.stderr, end="", file=sys.stderr, flush=True)
        data = json.dumps({"code": done.returncode, "output": done.stdout}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


if __name__ == "__main__":
    prepare()
    print("ready", flush=True)
    http.server.ThreadingHTTPServer(("", 8700), Agent).serve_forever()
