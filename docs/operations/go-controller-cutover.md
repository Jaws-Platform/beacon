# Replacing the Python controller with the Go controller

The Go controller reads and writes the same PostgreSQL data, speaks the same v1 protocol and takes the same environment as Beacon v0.9.1. Replacing one with the other is an image change under the existing stop and writer-grant procedure. The PostgreSQL image changes with it: its storage helper is now the same executable. It needs no schema migration and no Worker or proxy change.

This runbook records the cutover from v0.9.1. Later releases removed the SSM qualification, promotion and canary paths that it mentions, and refuse their settings at startup. [Retired release paths](../../README.md#retired-release-paths)

Only one controller may run against a project's data at a time. Never start the replacement while the previous task is running.

## Compatibility

| Area | Go controller |
| --- | --- |
| Schema | Unchanged: `beacon_local` at managed schema build 2. Startup verifies the build and the restricted runtime role exactly as before. No statement alters tables. |
| Journal | Operations, approvals and events written by v0.9.1 are read as they are. The handoff tests start Python, stop it mid-claim or mid-promotion, and continue on Go against the same database, and the reverse for rollback. |
| Protocol | Same routes, status codes, error codes and JSON fields. Two visible differences: responses are compact JSON, and a method other than GET or POST gets a JSON `501 {"error":"method_not_supported"}` in place of an HTML page. |
| Environment | Same names, defaults and parsing for all three modes. |
| Health check | The Tooling probe (`python -c "import socket; ..."`) is answered by the executable under that name. |
| Logs | Structured `key=value` lines on standard error. The DynamoDB mode still logs `poll complete` after each pass. |
| PostgreSQL image | Same base, guard, initialization and server settings. The writer grant has the same key and bytes, and WAL objects the same keys, checksum metadata and conditions, so either image continues an archive the other began. It no longer contains Python. |
| Not carried over | `BEACON_LEGACY_READBACK_ENABLED=true` is refused at startup. Do not cut over an installation that serves a frozen legacy snapshot. |

## Before the change

1. Record the image digests the service runs now, from the active task definition. These are the rollback target.

   ```sh
   aws ecs describe-task-definition --task-definition <family> \
     --query 'taskDefinition.containerDefinitions[].{name:name,image:image}'
   ```

2. Confirm the installation does not set `BEACON_LEGACY_READBACK_ENABLED=true`.
3. Confirm no promotion is mid-phase, or accept that its current lease is reconciled after the restart. `jaws beacon status --project NAME --operation-id ID` shows `promotion.state` and `due_at`.

## Change

Route the change through JAWS, as for any Tooling change.

1. Set the ECS desired count to zero and wait for the task to stop. The controller finishes in-flight requests and exits with status 0 on `SIGTERM`; PostgreSQL then shuts down within its stop timeout.
2. Verify positively that the task and any one-off writers have stopped and that PostgreSQL shut down cleanly.
3. Clear the current writer grant with the owner procedure, preserving its history.
4. Apply the task definition with the new Beacon and PostgreSQL image digests. Leave every environment value unchanged. The two images do not depend on each other's version, so either can also be changed alone.
5. Start one task.

## Verify

1. The task reaches `HEALTHY`.
2. An authenticated list and lookup return the operations that existed before the change, with unchanged fields.
3. A wrong-project read is refused with 403, and a claim on a project without an enrolled route returns `409 dispatch_paused`.
4. For an enrolled SSM or promotion route, the next wake reconciles the attempt that was outstanding: the claim keeps its `attempt_id` and increments `claim_version` (or the promotion `version`). A report under the earlier version is refused as stale.
5. The log shows no `level=ERROR` line.
6. `SELECT last_archived_wal, failed_count FROM pg_stat_archiver` shows a recent segment and no new failures, and the segment exists under `<installation>/wal/` in the backup bucket.

## Roll back

The Python image reads everything the Go controller writes, because neither changes the schema or the event shapes.

1. Set the desired count to zero and verify the stop and clean shutdown as above.
2. Clear the writer grant with the owner procedure.
3. Apply the task definition with the recorded previous image digests.
4. Start one task and repeat the verification.

Reconcile any Worker claim that was outstanding at the stop before arming further dispatch: the lease expires, and the next wake returns `reconcile_deploy` for the same attempt.
