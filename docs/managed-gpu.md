# Isolated GPU operations profile

[OpenAPI](../openapi/gpu.json) describes the dedicated v1 listener. The local and paused private release listeners retain their existing contracts. No shipped startup mode enables GPU operations. An offline installation injects an authenticated identity resolver, independently signed enrollment, trusted root, clock, conditional evidence archive, exact version reader and project wake sender into [OpenGPU](../internal/app/gpu.go). Existing release credentials confer no GPU access.

Bootstrap installs [migration 1](../internal/postgres/schema/gpu.sql) in a separate schema. A controller retains a PostgreSQL session lock and checks ownership on each project transaction. Project locks serialize admission, shared FIFO selection and capacity reservation. History and immutable launch identities are inserted with a versioned projection and an archive entry. Approval is recorded before admission. No FIFO number, clock or allowance starts until admission commits.

A startup pass and subsequent polls send only project and operation IDs. A Worker claims one action and confirms a one-use send after independently checking the plan and versions. A lost response permits observation only. Successful archive writes are required for permission. Cleanup can continue during archive outages. Repeated reports are idempotent and superseded versions fail. Event reads accept a version cursor and return up to 100 records.

Keep dispatch disabled for restores. Compare all later archive, guard, approval, cancellation, provider and accounting evidence before reactivation. Preserve status, reconciliation and cancellation through a rollback. A missing provider match retains the fence after an armed send. Never discard the database or turn a second scheduler on to clear it. Database session ownership alone does not fence a second physical volume. Private installation, independent workload enforcement and live storage qualification remain separate gates.

## Recovery checks

Before enabling dispatch, the [history check](../internal/postgres/gpu.go) compares each archived record with the event bytes, verifies contiguous versions and compares the independent archive count. A pending outbox row may still be undelivered. An extra archived operation, missing delivered event or conflicting record puts the recovered copy into inspection mode. It serves status, history and existing receipt replay. It cannot issue grants, process new work or drain another controller's queue. Reconcile the authoritative installation before restoring service.

The cancellation marker is written under the project lock before returning a cancellation response. An unavailable archive can delay acknowledgement while the separate startup fence still takes effect. A stop remains due until the provider interval, writer fence and drain are resolved. Read access uses current permissions. Download also checks the signed enrollment and grant as of original admission, so a later price change does not invalidate historical provenance.

## Installation dispatch and shutdown

The controller opt-in and an active project decision in the independent installation journal are both necessary for new approvals, admissions, resumes, launch claims and confirmations. A new journal starts closed. An installation operator records a signed cutoff before changing the controller. The next claim pauses unsent queued work, releases only settled slots and requests stop for outstanding work. A report received under cutoff cannot produce a passing proof, publish a result or authorize a replacement. A consumed permission with no known provider ID stays fenced.

Keep the current controller, Worker and archive running during cleanup. Current readers can still check status, retrieve earlier verified models and replay an existing receipt. Authorized callers can cancel. Cancel outstanding pauses explicitly or let the original deadline expire. A history-mismatched restored copy remains restricted to inspection.
