"""Read-only v1 projection of a frozen Beacon v0.1.0 release snapshot."""

from datetime import datetime, timezone

from local_operations import OperationError
from rehearsal.legacy_transfer import LegacyState, UnsafeSnapshot, document, freeze, original_attempt_id


SOURCE = "dynamodb-v0.1.0"
REQUIREMENTS = ("approval", "test", "healthy_for", "verified_evaluation")
EVIDENCE_FIELDS = ("gate_key", "admission_sha256", "attempt", "outcome", "source", "observed_revision")


def timestamp(epoch):
    # Invalid display times remain available in the frozen source record.
    if type(epoch) is int and 1 <= epoch <= 253402300799:
        return datetime.fromtimestamp(epoch, timezone.utc).isoformat()
    return None


def gate_view(release_id, index, phase, gate_index, requirement, evidence_row):
    kinds = [kind for kind in REQUIREMENTS if requirement.get(kind)] if isinstance(requirement, dict) else []
    if len(kinds) != 1:
        raise UnsafeSnapshot("A staged legacy gate has no single recognized requirement")
    kind = kinds[0]
    gate = {"gate_key": f"gate#{release_id}#{index}#{phase}#{gate_index}", "kind": kind,
            "requirement": requirement[kind] if isinstance(requirement[kind], str) else None,
            "evidence_status": "missing", "evidence": None}
    if evidence_row is None:
        return gate

    source = document(evidence_row["item"], "gate_evidence")
    evidence = {key: source[key] for key in EVIDENCE_FIELDS if isinstance(source.get(key), str)}
    for key in ("started_at", "completed_at"):
        evidence[key] = timestamp(source.get(key))
    gate["evidence"] = evidence
    gate["evidence_status"] = "recorded" if evidence_row["gate_binding_matches"] else "binding_mismatch"
    return gate


def stage_view(release_id, index, step, progress, gates):
    if not all(isinstance(step.get(key), str) and step[key] for key in ("target", "account_alias")):
        raise UnsafeSnapshot("A staged legacy route is missing its target or account alias")
    current = progress["stage_index"]
    observed = progress.get("observed", [])
    observation = observed[index] if index < len(observed) else None
    if index > current:
        status = "pending"
    elif index < current or progress["status"] == "complete":
        status = "completed"
    else:
        status = progress["status"]
    stage = {"stage_index": index, "target": step["target"], "account_alias": step["account_alias"],
             "status": status, "attempt_id": original_attempt_id(release_id, index) if index <= current else None,
             "expected_target_revision": progress.get("expected_target_revision")
             if index == current and isinstance(progress.get("expected_target_revision"), str) else None,
             "observed_target_revision": observation["revision"] if observation else None,
             "observed_at": timestamp(observation["confirmed_at"]) if observation else None}
    for phase in ("before", "after"):
        slot = phase + "_deploy"
        requirements = step.get(slot, [])
        if not isinstance(requirements, list):
            raise UnsafeSnapshot("A staged legacy route has an invalid gate list")
        stage[slot] = [gate_view(release_id, index, phase, i, requirement, gates.get(f"gate#{release_id}#{index}#{phase}#{i}"))
                       for i, requirement in enumerate(requirements)]
    return stage


def project_release(row, gate_rows):
    admission = document(row["item"], "admission")
    progress = document(row["item"], "progress")
    source_status = progress["status"]
    return {"project": row["project"], "operation_id": row["release_id"], "request_id": row["request_id"],
            "attempt_id": row["attempt_id"], "digest": admission["image"].rsplit("@", 1)[1], "image": admission["image"],
            "repository": admission["repository"], "deployment": admission["deployment"],
            "admission_sha256": row["admission_sha256"], "policy_revision": admission["policy_revision"],
            "status": "completed" if source_status == "complete" else source_status,
            "hold_reason": progress["reason"] if isinstance(progress.get("reason"), str) else None,
            "next_check_at": timestamp(row.get("next_check_at")), "source_next_check_epoch": row.get("next_check_at"),
            "source": SOURCE, "source_status": source_status, "source_version": row["source_version"], "read_only": True,
            "current_stage_index": progress["stage_index"],
            "stages": [stage_view(row["release_id"], i, step, progress, gate_rows)
                       for i, step in enumerate(admission["grant"]["route"])]}


class LegacyReadback:
    def __init__(self, database, project):
        snapshot = LegacyState(database).snapshot()
        if snapshot != freeze((row["item"] for row in snapshot.rows), snapshot.projects):
            raise UnsafeSnapshot("The legacy projection does not match the stored source records")
        if project not in snapshot.projects:
            raise UnsafeSnapshot("The configured project is absent from the frozen legacy snapshot")
        rows = [row for row in snapshot.rows if row["project"] == project]
        gates = {row["release_id"]: row for row in rows if row["kind"] == "gate"}
        self._operations = {row["release_id"]: project_release(row, gates) for row in rows if row["kind"] == "release"}

    def list(self):
        return list(self._operations.values())

    def lookup(self, operation_id):
        try:
            return self._operations[operation_id]
        except KeyError as error:
            raise OperationError(404, "operation_not_found") from error

    def events(self, operation_id):
        events = []
        for stage in self.lookup(operation_id)["stages"]:
            if stage["observed_at"]:
                events.append({"type": "target_observed", "created_at": stage["observed_at"],
                               "detail": {"stage_index": stage["stage_index"], "attempt_id": stage["attempt_id"],
                                          "target_revision": stage["observed_target_revision"]}})
            for slot in ("before_deploy", "after_deploy"):
                for gate in stage[slot]:
                    if gate["evidence"] is not None and gate["evidence"]["completed_at"] is not None:
                        events.append({"type": "gate_evidence_recorded", "created_at": gate["evidence"]["completed_at"],
                                       "detail": {"stage_index": stage["stage_index"], "phase": slot, **gate}})
        events.sort(key=lambda event: event["created_at"])
        return [{"sequence": i, **event} for i, event in enumerate(events, 1)]
