# Isolated GPU operations profile

[OpenAPI](../openapi/gpu.json) describes the dedicated v1 listener. The local and paused private release listeners retain their existing contracts. The dedicated `private-gpu` mode and the offline test installation each supply an authenticated identity resolver, independently signed enrollment, trusted root, clock, conditional evidence archive, exact version reader and project wake sender to [OpenGPU](../internal/app/gpu.go). Existing release credentials confer no GPU access.

Bootstrap installs [migration 1](../internal/postgres/schema/gpu.sql) in a separate schema. A controller retains a PostgreSQL session lock and checks ownership on each project transaction. Project locks serialize admission, shared FIFO selection and capacity reservation. History and immutable launch identities are inserted with a versioned projection and an archive entry. Approval is recorded before admission. No FIFO number, clock or allowance starts until admission commits.

A startup pass and subsequent polls send only project and operation IDs. A Worker claims one action and confirms a one-use send after independently checking the plan and versions. A lost response permits observation only. Successful archive writes are required for permission. Cleanup can continue during archive outages. Repeated reports are idempotent and superseded versions fail. Event reads accept a version cursor and return up to 100 records.

Keep dispatch disabled for restores. Compare all later archive, guard, approval, cancellation, provider and accounting evidence before reactivation. Preserve status, reconciliation and cancellation through a rollback. A missing provider match retains the fence after an armed send. Never discard the database or turn a second scheduler on to clear it. Database session ownership alone does not fence a second physical volume. Private installation, independent workload enforcement and live storage qualification remain separate gates.

## Recovery checks

Before enabling dispatch, the [history check](../internal/postgres/gpu.go) compares each archived record with the event bytes, verifies contiguous versions and compares the independent archive count. A pending outbox row may still be undelivered. An extra archived operation, missing delivered event or conflicting record puts the recovered copy into inspection mode. It serves status, history and existing receipt replay. It cannot issue grants, process new work or drain another controller's queue. Reconcile the authoritative installation before restoring service.

The cancellation marker is written under the project lock before returning a cancellation response. An unavailable archive can delay acknowledgement while the separate startup fence still takes effect. A stop remains due until the provider interval, writer fence and drain are resolved. Read access uses current permissions. Download also checks the signed enrollment and grant as of original admission, so a later price change does not invalidate historical provenance.

## Installation dispatch and shutdown

The controller opt-in and an active project decision in the independent installation journal are both necessary for new approvals, admissions, resumes, launch claims and confirmations. A new journal starts closed. An installation operator records a signed cutoff before changing the controller. The next claim pauses unsent queued work, releases only settled slots and requests stop for outstanding work. A report received under cutoff cannot produce a passing proof, publish a result or authorize a replacement. A consumed permission with no known provider ID stays fenced.

Keep the current controller, Worker and archive running during cleanup. Current readers can still check status, retrieve earlier verified models and replay an existing receipt. Authorized callers can cancel. Cancel outstanding pauses explicitly or let the original deadline expire. A history-mismatched restored copy remains restricted to inspection.

## Private installation

Set `BEACON_MODE=private-gpu` only on the dedicated controller. It listens on TCP 8443 on all IPv4 interfaces. Restrict ingress to the private network and preserve end-to-end client TLS. Use a protected `BEACON_DATABASE_URL` pointing to PostgreSQL at 127.0.0.1 with an explicit port and database name, without query parameters. Keep the database on the same trusted host or network namespace. The loopback hop uses no TLS.

Both `BEACON_GPU_BOOTSTRAP` and `BEACON_GPU_DISPATCH` default to `false`. Setting both to `true` fails startup. Reserve bootstrap for an empty installation. Restart with bootstrap off and check history before considering dispatch. Neither flag creates an activation or any human grant. The scheduler continues polling for cleanup while dispatch is disabled and history is current.

Set `BEACON_GPU_CONFIG` to an owner-controlled JSON file. The [installation types](../internal/app/private_gpu.go) define the exact fields.

| Field | Required value |
| --- | --- |
| `Region`, `ToolingAccount`, `JournalBucket` | Fixed AWS region, 12-digit account and protected versioned Tooling journal |
| `Certificate`, `Key`, `ClientCA` | Paths to PEM server chain, matching key and dedicated client trust bundle |
| `Root` | Base64 encoding of the 32-byte Ed25519 installation public key |
| `Directory` | Path to the JSON certificate directory |
| `Projects` | Project names mapped to objects containing `Enrollment` (signed JSON file path), `Worker` (fully qualified Lambda ARN ending in a positive numeric version), `Bucket` (unique result bucket) and `Account` (workload account) |

The directory maps `sha256:` plus the lowercase hex digest of the DER leaf certificate to an object with `Project`, `Actor` and boolean `Worker`. Issue separate credentials after checking human identity or the CI repository, workflow and protected ref. Only Worker credentials can claim, confirm and report. Human and CI credentials use current permissions from the signed project policy. TLS 1.3 is mandatory. The listener rejects bearer tokens. Replace the protected directory and enrollments atomically for revocations. Rotate the server identity, CA or configuration through a controlled restart.

Limit the controller to invocation of the listed versions, conditional creation of archive and cancellation records, journal reads and archive inventory, and version-specific result reads with matching owner and key grants. Keep activation, workload permits, Batch access, training writes and issuer credentials outside this identity. Enforce versioning, conditional creation and retention in storage policy, including protection against delete markers and lifecycle expiration. The [S3 adapter](../internal/awsadapter/gpu_storage.go) checks owner, version and write checksum. An unavailable journal or unverified read cannot grant permission.
