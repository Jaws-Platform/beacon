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
Only the [releases that Beacon runs](docs/releases.md) hand work to a Worker.

### CI image admission while paused

The owner can provide optional `BEACON_CI_PUBLISHERS` bindings keyed by project and deployment. Each binding contains `publisher_role_id`, `source_repository`, and `policy_revision`. Give that role only the `publisher` grant and the exact private API project admission POST. A CI-enabled project uses publisher admission in place of the unbound legacy submission.

Send the usual request ID and digest plus a `publication` object with `source_repository`, `deployment`, `policy_revision`, and optional `evidence_digest`. Beacon checks the authenticated publisher and protected binding and commits the publication with the admission event. An identical retry returns the original operation and publication. Changing the image or evidence under the same request ID is a conflict. Outside a release that Beacon runs, the operation reports `dispatch_paused` and is neither due nor claimable. The evidence digest is an audit reference.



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

### Retired release paths

Pipeline releases (`BEACON_RELEASES`) replaced three older paths, which Beacon
no longer has: the private SSM qualification routes, held promotions with their
signed executions, and the one-operation canary. Beacon refuses to start when
any of their settings is present, even empty: `BEACON_SSM_ROUTES`,
`BEACON_HELD_PROMOTIONS`, `BEACON_PROMOTION_EXECUTIONS` or
`BEACON_CANARY_CONFIG`. It also refuses grants that name the `canary_operator`
role. The `canary/wake`, `canary/claim` and `canary/report` routes, the
promotion forms of claim and report, the `promotion` object of a lookup and the
`beacon retry-id` command are gone.

Their records stay in the database unchanged, and `GET .../events` still shows
them. An operation that an SSM route admitted is never claimed, reported on or
woken again.
