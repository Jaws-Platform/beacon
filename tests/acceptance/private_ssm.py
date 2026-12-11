"""Exercise dispatch admission, leases, gate receipt and timeout on PostgreSQL."""

import argparse
import concurrent.futures
import json
from pathlib import Path
import sys
from types import SimpleNamespace

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
from local_operations import OperationError, Operations
from local_postgres import Postgres
from private_api import load_held_promotions


ROOT = Path(__file__).resolve().parents[2]
REPO = "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather"
DIGEST = "sha256:" + "a" * 64
SCOPE = {"deployment": "release", "policy_revision": "reviewed-3", "source_repository": REPO,
         "binding_digest": "sha256:" + "b" * 64,
         "worker_arn": "arn:aws:lambda:us-east-1:111111111111:function:qualify:2",
         "worker_role_id": "AROAABCDEFGHIJKLMN12"}
PUBLICATION = {"deployment": "release", "policy_revision": "reviewed-3", "source_repository": REPO,
               "evidence_digest": "sha256:" + "c" * 64}


def expect_error(fn, code):
    try:
        fn()
    except OperationError as error:
        assert error.code == code
    else:
        raise AssertionError(f"expected {code}")


def run_test(dsn):
    database = Postgres(dsn)
    with database.transaction() as run:
        run((ROOT / "local_schema.sql").read_text())
    ops = Operations(database, SimpleNamespace(
        project="weather", poll_seconds=1, bake_seconds=1, max_observation_gap_seconds=10,
        claim_seconds=120, legacy_admission_guard_enabled=False,
    ))
    paused = ops.submit("paused", DIGEST, publication=PUBLICATION)[1]
    operation = paused["operation_id"]
    assert ops.submit("paused", DIGEST, publication=PUBLICATION, ssm_scope=SCOPE)[1] == paused
    assert ops.claim(operation, ssm_scope=SCOPE) is None
    assert not ops.due(ssm_scope=SCOPE)

    def submit(name):
        try:
            return ops.submit(name, DIGEST, publication=PUBLICATION, ssm_scope=SCOPE)[1]
        except OperationError as error:
            assert error.code == "ssm_run_already_active"
            return None

    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        contenders = list(pool.map(submit, ("one", "two", "three", "four")))
    [accepted] = [row for row in contenders if row is not None]
    operation = accepted["operation_id"]
    assert ops.due(ssm_scope=SCOPE) == [operation]
    assert operation not in ops.due()
    assert ops.claim(operation) is None
    drifted = SCOPE | {"policy_revision": "reviewed-4"}
    assert not ops.due(ssm_scope=drifted)
    assert ops.claim(operation, ssm_scope=drifted) is None

    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        claims = list(pool.map(lambda _: ops.claim(operation, ssm_scope=SCOPE), range(4)))
    [launch] = [claim for claim in claims if claim is not None]
    assert launch["action"] == "deploy"
    assert launch["ssm_scope"] == SCOPE
    assert not ops.due(ssm_scope=SCOPE)
    with database.transaction() as run:
        run("UPDATE beacon_local.operations SET next_check_at = clock_timestamp() WHERE operation_id = $1", operation)
    reconciliation = ops.claim(operation, ssm_scope=SCOPE)
    assert reconciliation["action"] == "reconcile_deploy"
    assert reconciliation["attempt_id"] == launch["attempt_id"]
    assert reconciliation["claim_version"] == launch["claim_version"] + 1

    receipt = {"attempt_id": launch["attempt_id"], "claim_version": reconciliation["claim_version"],
               "observed_digest": DIGEST, "revision": "candidate-revision",
               "gate_command_id": "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb",
               "gate_evidence_digest": "sha256:" + "d" * 64, "gate_outcome": "passed"}
    expect_error(lambda: ops.report(operation, receipt), "ssm_report_required")
    expect_error(lambda: ops.report_ssm(operation, receipt | {"claim_version": 1}, SCOPE), "stale_claim")
    expect_error(lambda: ops.report_ssm(operation, receipt, drifted), "ssm_scope_changed")
    wrong = receipt | {"observed_digest": "sha256:" + "e" * 64}
    expect_error(lambda: ops.report_ssm(operation, wrong, SCOPE), "deployed_digest_mismatch")
    assert ops.lookup(operation)["status"] == "deploying"
    ops.report_ssm(operation, receipt, SCOPE)
    assert ops.lookup(operation)["status"] == "completed"
    assert ops.events(operation)[-2]["detail"] == receipt
    expect_error(lambda: ops.report_ssm(operation, receipt, SCOPE), "stale_claim")

    binding = {
        "project": "weather", "operation_id": operation, "digest": DIGEST, "deployment": "release",
        "policy_revision": "prod-reviewed-1", "policy_digest": "sha256:" + "e" * 64,
        "development": {"attempt_id": launch["attempt_id"], "policy_revision": PUBLICATION["policy_revision"],
                        "source_repository": REPO, "build_evidence_digest": PUBLICATION["evidence_digest"],
                        "gate_evidence_digest": receipt["gate_evidence_digest"]},
        "target": {"account_id": "333333333333", "region": "us-east-1", "instance_id": "i-0123456789abcdef0",
                   "repository": "333333333333.dkr.ecr.us-east-1.amazonaws.com/weather"},
    }
    [validated] = load_held_promotions(json.dumps([binding]), {"weather": {}})
    assert validated == binding
    foreign = binding | {"target": binding["target"] | {"account_id": "222222222222", "repository": REPO}}
    try:
        load_held_promotions(json.dumps([foreign]), {"weather": {}})
    except ValueError:
        pass
    else:
        raise AssertionError("Promotion target reused the entry workload account")

    def prepare(candidate):
        with database.transaction() as run:
            ops.record_held_promotion(run, candidate)

    expect_error(lambda: prepare(binding | {"operation_id": paused["operation_id"]}),
                 "held_promotion_development_not_accepted")
    bad_evidence = binding["development"] | {"gate_evidence_digest": "sha256:" + "f" * 64}
    expect_error(lambda: prepare(binding | {"development": bad_evidence}), "held_promotion_development_not_accepted")
    with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
        list(pool.map(prepare, (binding, binding)))
    [held] = [event for event in ops.events(operation) if event["type"] == "promotion_stage_held"]
    assert held["detail"] == {"binding": binding, "state": "awaiting_approval"}
    assert ops.lookup(operation)["status"] == "completed"
    assert ops.claim(operation, ssm_scope=SCOPE) is None
    assert not ops.due(ssm_scope=SCOPE)
    expect_error(lambda: prepare(binding | {"policy_revision": "prod-reviewed-2"}), "held_promotion_binding_conflict")

    failed = submit("failed")["operation_id"]
    failure_claim = ops.claim(failed, ssm_scope=SCOPE)
    failure = receipt | {"gate_outcome": "failed", "gate_failure": "command_failed",
                         "attempt_id": failure_claim["attempt_id"], "claim_version": failure_claim["claim_version"]}
    ops.report_ssm(failed, failure, SCOPE)
    assert ops.lookup(failed)["hold_reason"] == "ssm_gate_failed"
    assert not ops.due(ssm_scope=SCOPE)
    assert ops.claim(failed, ssm_scope=SCOPE) is None
    assert ops.events(failed)[-1]["detail"] == failure
    assert submit("blocked-after-failure") is None
    assert ops.cancel(failed)[1]["status"] == "cancelled"

    timed_out = submit("timeout")["operation_id"]
    with database.transaction() as run:
        run("UPDATE beacon_local.operations SET created_at = clock_timestamp() - interval '21 minutes' WHERE operation_id = $1",
            timed_out)
    assert ops.claim(timed_out, ssm_scope=SCOPE) is None
    assert ops.lookup(timed_out)["hold_reason"] == "ssm_qualification_timed_out"
    assert not ops.due(ssm_scope=SCOPE)
    print("Verified PostgreSQL single run, lost wake reconciliation, checked gate receipt, held promotion and timeout.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--disposable-dsn", required=True)
    run_test(parser.parse_args().disposable_dsn)
