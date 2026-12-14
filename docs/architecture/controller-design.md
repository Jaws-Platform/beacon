# Beacon controller design

Beacon is one Go executable. It serves the v1 protocol and PostgreSQL schema that Core installations and Workers already use. This page describes how the source is arranged and where to make a change. [Deployment topology](JAWS-Beacon-High-Level-Architecture-Design.md) · [Cutover and rollback](../operations/go-controller-cutover.md)

## Layers

Dependencies point inward. `internal/architecture_test.go` fails the build's tests when a decision package imports HTTP, SQL or AWS, when a driver is imported outside its adapter, or when the controller could start another program.

| Package | Responsibility | May import |
| --- | --- | --- |
| `internal/operation` | Deterministic decisions for one deployment operation: admission, replay, claims and leases, observation and bake, approval verdicts, cancellation, the private SSM gate receipt. | Standard library, `canonical` |
| `internal/promotion` | Held stages, signed approval and retry parsing, the promotion journal's enroll, claim and report decisions, retry and phase identities. | Standard library, `canonical`, `operation` |
| `internal/release` | One release through the stages of its pipeline: admission against the template, claims, what each report means, time limits, approval, cancel, retry. `simulate_test.go` drives it with a model host. [Releases](../releases.md) | Standard library, `canonical`, `operation`, the contract's `pipeline` |
| `internal/control` | Use cases. Each one opens a transaction, locks the project, reads the current record, calls a decision and stores the result. Also grants, publisher and SSM route parsing, and the canary's fence ordering. Storage and the canary's AWS authority are interfaces defined here. | The decision packages |
| `internal/postgres` | The only SQL. Named operations for the `beacon_local` and `beacon_release` schemas, the project advisory lock, and startup verification of a managed installation. | `pgx/v5` |
| `internal/httpapi` | The only HTTP server code: Chi routing, Huma operation registration, hand-written request decoding, authorization before any body is read, error mapping, the OpenAPI documents. | Chi, Huma |
| `internal/awsadapter` | Lambda wakes, KMS verification and S3 conditional markers for the canary, and the write-once objects of the PostgreSQL image's storage helper, each with bounded attempts and timeouts. | AWS SDK for Go v2 |
| `internal/scheduler` | Due-work passes and the loopback HTTP wake of the local mode. | Standard library |
| `internal/legacy` | The original DynamoDB poller. | AWS SDK for Go v2 |
| `internal/app` | Environment parsing for each mode, fail-closed startup order, wiring, graceful shutdown. Also the storage helper's validation and task identity. | Everything above |
| `cmd/beacon` | The process: signals, logging, and the `healthcheck`, `openapi`, `retry-id` and `storage` subcommands. | `app`, `httpapi`, `promotion` |

A decision takes the current record, the caller's input and the time, and returns the next record and the events to append. Time and identifiers are arguments, so a transition is tested with plain values and no web server, database or AWS emulator:

```go
state, events, claim := operation.DecideClaim(state, admitted, scope, pending, now, timing)
```

To change a transition, edit the decision and its test in `internal/operation` or `internal/promotion`. To change what a route accepts or returns, edit `internal/httpapi` and run `make openapi`. To change a query, edit `internal/postgres/queries.go`.

## Runtime modes

`BEACON_MODE` selects one mode. Each validates its whole environment before it listens or writes, and exits with status 1 and one line on a configuration it cannot honor.

| Mode | Purpose | Listens |
| --- | --- | --- |
| `dynamodb` (default) | Poll enrolled DynamoDB partitions and wake their Workers. | Nothing |
| `local-api` | Loopback development profile on PostgreSQL with one bearer token per role. | `127.0.0.1` |
| `private-api-paused` | The managed profile behind the Release Tooling proxy: mutual TLS with a pinned client certificate, IAM principal grants, and general dispatch paused. Only enrolled canary, SSM and promotion routes and enrolled releases hand out work. | `0.0.0.0:8443` |

## HTTP API

Authorization runs before a request body is read: route shape, then project and principal, then the 16 KiB body limit, then decoding. Errors are `{"error":"code"}`. Unknown paths, queries, trailing slashes and encoded paths are `404 route_not_found`; there are no redirects and no documentation endpoints.

`openapi/local.json` and `openapi/private.json` are OpenAPI 3.1 documents generated offline from the same registrations the listener serves. Each operation carries `x-jaws-role` and `x-jaws-exposure`, which lists the gateways that forward it (`private`, `hosted-ci`, or none for `/healthz`). CI fails when the committed documents drift.

## Image

The image is the static executable on a distroless base with CA roots, running as a non-root user. It contains no shell and no interpreter. Release Tooling's task definition probes the container with `python -c "import socket; ..."`, so `/usr/local/bin/python` links to the executable, which answers exactly that TCP probe and refuses any other use. `beacon healthcheck` is the native equivalent for a later Tooling release.

The PostgreSQL image is the pinned PostgreSQL base with the startup guard and the same executable. Its entrypoint runs `beacon storage claim` before the server starts, which writes the installation's writer grant with the task's ARN and fails if a grant exists. It then adds the release schema on a private socket, so that the controller cannot connect early. The server's `archive_command` is `beacon storage archive %p %f`, which stores each WAL file once and accepts a repeat only when the stored object has the same checksum. Neither image contains Python.

## Tests

| Layer | Where | Needs |
| --- | --- | --- |
| Decisions, parsing, adapters against loopback endpoints | `internal/*/…_test.go` | Nothing |
| Use cases and the private API over real mutual TLS | `internal/control`, `internal/httpapi` | Disposable PostgreSQL |
| Black-box processes over HTTP, restart and handoff proofs | `tests/acceptance` | Disposable PostgreSQL |
| The controller image as ECS runs it, with DynamoDB Local and a fake Lambda; the PostgreSQL image archiving WAL to a stand-in bucket | `tests/image` (build tag `image`) | Docker |

`make parity` runs the black-box suite against this controller, against the last Python controller (v0.9.1, `5af0e05f7302d0de35e28132c6d2800a89e75de9`), and across a handoff between the two on one database, in both directions.

## Known limits

- Legacy snapshot readback (`BEACON_LEGACY_READBACK_ENABLED=true`) is refused at startup. Its snapshot reader was never part of the reviewed source, so its format cannot be verified here.
- The canary's KMS, S3 and Lambda calls, and the storage helper's S3 calls, are tested against loopback endpoints and in-process fakes. They have not run against AWS from this controller.
- The PostgreSQL image's mount guard and writer claim need a Fargate task, so the image test starts the server past them. The claim is tested in process.
