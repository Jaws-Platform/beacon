[![JAWS](https://raw.githubusercontent.com/Jaws-Platform/jaws-branding/main/assets/banner/jaws-readme-banner.png)](https://github.com/Jaws-Platform)

# beacon

[![GitHub release](https://img.shields.io/github/v/release/Jaws-Platform/beacon?label=release)](https://github.com/Jaws-Platform/beacon/releases/latest)
[![CI](https://github.com/Jaws-Platform/beacon/actions/workflows/ci.yml/badge.svg?event=pull_request)](https://github.com/Jaws-Platform/beacon/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](https://github.com/Jaws-Platform/beacon/blob/main/LICENSE)

Beacon is the JAWS controller that wakes a project's release worker when a recorded check becomes due. It runs as a long-lived Fargate task in the platform owner's Tooling account. On startup it polls immediately, so a replacement task can find the original release after an outage.

[Beacon High-Level Architecture Design](docs/architecture/JAWS-Beacon-High-Level-Architecture-Design.md) describes the bundled PostgreSQL profile, API and network boundaries, and release flow.

The controller is one Go executable in an image without a shell or interpreter. [Controller design](docs/architecture/controller-design.md) covers the source layout, runtime modes and tests. The v1 HTTP API is described by [openapi/private.json](openapi/private.json) and [openapi/local.json](openapi/local.json). [Replacing the Python controller](docs/operations/go-controller-cutover.md) covers cutover and rollback from v0.9.1.

The [managed GPU operations guide](docs/managed-gpu.md) covers the opt-in private mTLS API and the offline fixture. Run `beacon openapi gpu` to print its [specification](openapi/gpu.json). Existing release modes keep GPU operations disabled.

Beacon can also [run a release through the stages of its pipeline](docs/releases.md): prepare, approval, deploy, check, healthy period and restore. It does so only for deployments in `BEACON_RELEASES`. No released Worker supports it yet.

## Legacy DynamoDB Core integration

Core v0.7.0 supplies `RELEASE_TABLE` (the DynamoDB table name) and `PROJECT_WORKERS` (a JSON object mapping each enrolled project to its exact Lambda function ARN). The image targets Linux x86_64 and uses the AWS SDK's region and task credentials. The integration baseline is Core v0.7.0 with Contract v0.7.0. [Released installer](https://github.com/Jaws-Platform/core/blob/5fd58334bdb280ebec2eb9cf4c05edbc68e9826f/internal/provider/releasetooling/module/main.tf) · [Operator guide](https://github.com/Jaws-Platform/core/blob/5fd58334bdb280ebec2eb9cf4c05edbc68e9826f/examples/release-tooling/README.md) · [Contract](https://github.com/Jaws-Platform/contract/tree/b2583f6a847ec893ec0653bd69b5c94090e9cfca)

| Release row field | DynamoDB type | Meaning |
| --- | --- | --- |
| `project` | String, partition key | Exact enrolled project label |
| `release_id` | String, sort key | Stable identity of the release within its project |
| `next_check_at` | Number, optional | Unix time in seconds (UTC). A value at or before the poll's start is due. Omit it when no check is scheduled. |
| `current_attempt` | String | The worker's durable attempt identifier for the release |

The keys come from Core. The scheduling and attempt fields are the record format used by this controller and its local worker fixture.

Beacon queries each enrolled partition, follows every page and filters on `next_check_at`. DynamoDB reads the partition before applying that filter, so read cost grows with release history. The default delay between passes is 30 seconds, configurable through `BEACON_POLL_SECONDS`.

For each due row Beacon invokes the worker mapped to that partition with Lambda invocation type `Event`. The wake identifies the release, for example `{"project":"aster","release_id":"release-17"}`. A wake can arrive more than once. A due row remains discoverable until its worker changes the schedule.

The worker must reread its release, conditionally claim the current attempt, reconcile any prior provider operation and verify required gate evidence before changing a target. Beacon has permission to query enrolled partitions and invoke their workers. Core v0.7.0 gives the installed workers project-scoped reads. Durable claims and target actions in AWS require a qualified worker and corresponding IAM changes.

## Upgrade an installation

Each release publishes the Beacon and PostgreSQL images as ARM64 OCI archives with `SHA256SUMS` and `oci-manifests.txt`, and pushes the same images, with the same digests, to JAWS's ECR Public repositories `jaws-beacon` and `jaws-postgres` (tag `vX.Y.Z`). [.jaws/jaws.hcl](.jaws/jaws.hcl) ([owner review](.jaws/README.md)) declares those repositories and the publish job to JAWS, which creates them and the role the release workflow assumes. Run them from a private copy by digest: an ECR pull-through cache rule for `public.ecr.aws` makes one. To move an installed PostgreSQL-runtime Beacon to a release, use the JAWS CLI from Core v0.25.0 or later with a role in the Tooling account.

```sh
jaws beacon upgrade preview --service-arn "$service" --plan beacon-upgrade.json
jaws beacon upgrade apply --plan beacon-upgrade.json --plan-sha256 <digest printed by the preview>
```

The preview changes nothing. The apply copies both images into the installation's private ECR, refuses a PostgreSQL major change, stops the task, proves the stop, clears the writer grant, starts one task on the new images and verifies it. If the new task does not become healthy, it returns to the earlier images. [Steps, recovery and permissions](https://github.com/Jaws-Platform/core/blob/main/docs/beacon-upgrades.md)

## Build and test

From this repository, with Make, Go 1.26.10 or later and Docker configured to run Linux/amd64 containers, run

```sh
make test
```

`make unit` runs the Go tests. Decisions, parsing and adapters need nothing else. The use-case, private API and black-box process tests use a disposable PostgreSQL: the one named by `BEACON_TEST_POSTGRES_URL` (a superuser URL on `127.0.0.1`), or a throwaway container started for the run. The black-box suite starts the controller as a process and proves, among other things, that after a stop during a claim the next controller reconciles the same attempt and completes it once.

`make acceptance` builds `jaws-beacon:local` and exercises its normal entry point against DynamoDB Local and a fake Lambda endpoint. The test uses two fictional projects. It stops Beacon while both checks are in the future, waits for the first to become overdue, and starts Beacon against the same table. It replays the observed wake and checks the worker's recorded attempt and simulated deployment count. It also builds `jaws-beacon-postgres:local` and checks that its server archives a completed WAL segment to a stand-in bucket. The fixture runs in its own image and owns its test writes.

`make parity` runs the black-box suite against the last Python controller (v0.9.1) as well, and across a handoff between the two on one database, in both directions. It needs Python 3 and libpq.

To build only the controller image, run `make image`; for the PostgreSQL image, `make postgres-image`. Base images are pinned by digest and Go modules by `go.sum`. Run `go mod vendor` first to build without network access. After changing a route, run `make openapi` to regenerate the API documents; `make check-openapi` fails when they are out of date.

## Paused private PostgreSQL API

The paired Tooling task runs `BEACON_MODE=private-api-paused` with
`BEACON_DISPATCH_ENABLED=false`. The server requires the Tooling proxy's
exact mTLS client certificate and authorizes its IAM session assertion by
project. Admissions, history, and cancellation are available to their
specific grants. Ordinary Worker claims and reports return `dispatch_paused`.

### CI image admission while paused

The owner can provide optional `BEACON_CI_PUBLISHERS` bindings keyed by project and deployment. Each binding contains `publisher_role_id`, `source_repository`, and `policy_revision`. Give that role only the `publisher` grant and the exact private API project admission POST. A CI-enabled project uses publisher admission in place of the unbound legacy submission. It cannot share the canary project.

Send the usual request ID and digest plus a `publication` object with `source_repository`, `deployment`, `policy_revision`, and optional `evidence_digest`. Beacon checks the authenticated publisher and protected binding and commits the publication with the admission event. An identical retry returns the original operation and publication. Changing the image or evidence under the same request ID is a conflict. Without an enrolled SSM route, the operation reports `dispatch_paused` and is neither due nor claimable. The evidence digest is an audit reference for later gate verification.



Build the application and guarded PostgreSQL images for Linux ARM64 with
`docker build --platform linux/arm64 .` and
`docker build --platform linux/arm64 -f Dockerfile.postgres .`.
The PostgreSQL image requires a hard NFS mount, an owner-controlled S3 writer
grant, and either explicit empty-store bootstrap or the expected retained
installation and database identity. Its normal runtime user cannot change
schema or rewrite history. At every start, the image adds the
[release schema](docs/releases.md#storage-and-going-back) if the database lacks it. The image carries the Beacon executable for
`beacon storage claim`, which writes the grant, and `beacon storage archive`,
which PostgreSQL runs for each completed WAL file. Neither overwrites an
existing object.

### Private SSM qualification

An optional `BEACON_SSM_ROUTES` object keyed by project enables one enrolled
CI deployment per configured project. Each route supplies `deployment`,
`binding_digest` (the SHA-256 of the exact Worker enrollment JSON bytes), and
`worker_arn` (the reviewed regional numeric Lambda version ARN). Beacon
resolves its publisher, repository and revision from the existing CI binding.
The route requires one dedicated Worker and CI publication evidence. The
general dispatcher stays disabled.

Beacon records the protected Worker and route binding with each new submission.
Previously paused submissions stay held. A new CI run can enter only once
while the project has an active qualification. A matching private Worker claims
through the regular claim and report endpoints. Each later wake keeps the
original attempt and only reconciles a previously issued Apply. Completion
requires a receipt for the exact digest from the offline gate. A missing receipt
holds the run, and after twenty minutes the attempt needs reconciliation
before another can proceed. The stored receipt identifies the running revision,
gate command and evidence checksum. Completion covers this one enrolled
target. A separate stage needs its own promotion and recovery authority.

Run `go test ./internal/control/ ./tests/acceptance/` with
`BEACON_TEST_POSTGRES_URL` naming a disposable local PostgreSQL to verify the
scoped admission and retry contract.

### Held promotion registration

Set `BEACON_HELD_PROMOTIONS` in the protected runtime configuration to register a
next-stage target for a completed private SSM qualification. The JSON array
entries identify the project, operation, deployment, immutable image digest,
Production policy revision and policy digest. Each `development` binding
supplies the original attempt, policy revision, source repository, build evidence
digest and passing gate evidence digest. Each `target` binding supplies
`account_id`, `region`, `instance_id` and the exact ECR `repository` in the
distinct destination account.

Beacon verifies the binding against its durable admission and passing gate event
before recording `promotion_stage_held` in the same operation's event history.
Replaying identical configuration reuses the held stage. A conflicting binding
fails startup. This registration carries no execution authority. The operation
stays completed for Development and no wake or approval is scheduled.

### Governed promotion execution

A Tooling owner can add one `BEACON_PROMOTION_EXECUTIONS` entry per project
after independently reviewing its held binding, strength evidence and recovery.
Each entry supplies a numbered `worker_arn`, plus a base64 `payload` and
`signature`. The UTF-8 payload contains exactly `project`, `operation_id`,
`approval_id` (a unique UUID), `digest`, `held_policy_digest`,
`execution_binding_digest`, one policy evidence digest, `approved_at`,
`execute_before` and `recover_before`. Use `sha256:` digests and UTC timestamps
ending in `Z`. Sign the exact payload bytes with the approved owner's Ed25519
key. The Worker verifies the signature against its protected key enrollment
before requesting AWS effects. The execution binding digest is the SHA-256 of
the exact Worker configuration bytes, including its pinned forward and recovery
runbooks.
The protected policy selects the evidence. Sign `policy_evidence_digest` for
an owner-reviewed gate receipt. Existing strength-gated bindings can still use
`strength_evidence_digest`. Supply exactly one of these fields.

Beacon registers the authorization against the prior completed Development event
and preserves that result. It uses the existing private claim and report paths,
with a promotion discriminator, for a separate append-only execution journal.
Duplicate wakes share a leased attempt and deterministic AWS token. Beacon
schedules recovery after a confirmed terminal forward failure. Uncertain
expired execution stays held for operator reconciliation. A project with an
active or unresolved promotion cannot launch another private SSM qualification.

Leave the execution map empty for a stage awaiting manual approval. Keep the
corresponding Worker version, proxy role, document and Automation role bindings
under owner control. Use an operator recovery procedure before replacing the
binding of an active stage.

### One-operation canary

The optional `BEACON_CANARY_CONFIG` enables a dedicated qualification route while
`BEACON_DISPATCH_ENABLED=false`. Tooling binds a project, request ID, run ID,
numbered Worker ARN, isolated function and alias, same-account asymmetric KMS
key ARN and independent marker bucket. A dedicated IAM operator calls
`POST /v1/projects/{project}/operations/{id}/canary/wake` after the matching
operation has been admitted. The Worker alone may use its `canary/claim` and
`canary/report` routes. The standard controller and Worker claim/report paths
retain their existing behavior.

Send a JSON envelope with string `payload` and base64 `signature`. Sign the exact
UTF-8 payload with KMS `RSASSA_PKCS1_V1_5_SHA_256`. The payload is compact ASCII
JSON with lexically sorted keys and no extra whitespace. It binds `run_id`,
`project`, `request_id`, `operation_id`, `attempt_id`, `worker_arn`,
`function_arn`, `alias`, `predecessor_version`, `predecessor_revision`,
`candidate_version`, `candidate_sha256` (lowercase hex), and integer UTC
`issued_at` and `expires_at` (Unix seconds, at most 900 seconds apart).

Beacon verifies the signature and admission, reserves both uses with conditional
creates at `beacon-canary/{run_id}/wake.json` and `claim.json`, and records the
reservation and outcome in PostgreSQL. Give the task conditional-create
authority for only those keys. The bucket must deny replacement and deletion of
the markers during the qualification and recovery window. Retain both markers
across database restores and reconcile an ambiguous provider outcome before
closing the run. Each run ID is single use.

### Retrying after manual recovery

If recovery reports a terminal failure, the owner must independently reconcile both targets and
record the outcome before retrying. A retry keeps the same project, completed operation, image and
held policy. Use a newly pinned execution binding and a fresh signed window. Include a `retry` object
alongside the envelope with the previous row’s `version`, `previous_approval_id`, `forward_execution_id`,
`recovery_execution_id` and the SHA-256 `reconciliation_digest` of the owner's private evidence.
Set `approval_id` to the output of `beacon retry-id`, which reads `{"approval": {...}, "retry": {...}}`
on standard input, before signing the payload.
The UUID binds the reconciliation and approval fields to the signature verified by the Worker.
The owner is responsible for validating the evidence itself.

Only a held, failed recovery with both execution IDs and no pending wake can be superseded.
Beacon appends a new forward attempt under the project lock and preserves the old events.
The original envelope cannot wake the new attempt. A different active or unresolved operation
still blocks admission. Keep the retry object with the route on restart.

### Reading the latest promotion

Use `jaws beacon status --project NAME --operation-id ID` with the existing project reader.
The single-operation GET keeps the original operation's `status`. When a promotion has started,
the separate `promotion` object shows the latest state, phase, version, execution IDs, due time,
outcome and any evidence digest. A completed operation can have a failed promotion.
Check `promotion.state` for `promoted`, `recovered` or `held`.

The response includes the SHA-256 hex digest of the decoded approval payload and, for a retry,
the digest of its compact, sorted JSON reference. It omits the envelope and retry inputs.
This lookup reads only the latest promotion record even when the full event history exceeds
a gateway response limit. Event history and list responses are unchanged.
