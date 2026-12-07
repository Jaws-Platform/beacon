"""Startup compatibility for a Beacon image built with managed database metadata."""

import json
from pathlib import Path


SCHEMA_RANGES = {1: (1, 2), 2: (2, 2)}


def check_startup(run, *, managed_only=False):
    manifest = Path(__file__).with_name("private_schema_release.json" if managed_only else "schema_release.json")
    if not manifest.exists():
        if managed_only:
            raise ValueError("Private Beacon requires an installed schema compatibility manifest")
        run(Path(__file__).with_name("local_schema.sql").read_text())
        return None
    release = json.loads(manifest.read_text())
    build = release.get("build")
    if type(build) is not int or build not in SCHEMA_RANGES:
        raise ValueError("Unrecognized Beacon schema build")
    rows = run("SELECT version FROM beacon_local.schema_version WHERE singleton")
    if len(rows) != 1:
        raise ValueError("Managed Beacon schema version is missing")
    version = int(rows[0]["version"])
    minimum, maximum = SCHEMA_RANGES[build]
    if not minimum <= version <= maximum:
        raise ValueError(f"Beacon build {build} cannot serve schema {version}; supported range {minimum}–{maximum}")
    return build
