# Rehearsal

Runs the released programs of a JAWS installation together on one machine, through every way a release can end, without an AWS account. Run it before a live window, and after a component's release.

```sh
make rehearsal
```

It needs Go, Docker and Python 3. The first run downloads the programs. A run takes about 15 minutes on an ARM machine. The Beacon and Worker images exist for ARM64 only, so any other machine needs emulation. To run one scenario:

```sh
go test -tags rehearsal ./tests/rehearsal -run 'TestApprovals/used_again' -v
```

## What runs

| Part | What it is |
| --- | --- |
| Beacon, PostgreSQL, Worker | The published images, unmodified |
| `jaws` | The published CLI. It enrolls, submits, follows, approves, cancels and retries |
| `proxy.py` | The published proxy of Release Tooling, behind stand-ins for both API gateways |
| `adapter.py` and the three SSM documents | The published host adapter, on two hosts. `dev` is offline and has the image's check. `prod` is online and finishes its game before it stops |
| STS, ECR, Systems Manager, Lambda, API Gateway | [standin/aws.py](standin/aws.py), under the real host names and with a certificate of a test authority |
| Docker and the bot on a host | The adapter's own test fixture, with three small additions in [standin/host.py](standin/host.py) |

[versions.json](versions.json) pins every one by digest or checksum. To try a local build in place of a release, name its image:

```sh
REHEARSAL_WORKER=jaws-worker:local make rehearsal
```

`REHEARSAL_BEACON` and `REHEARSAL_POSTGRES` work the same way. For another component, change its URL and checksum in `versions.json`.

## How a scenario is judged

By what happened on the hosts, and then by what Beacon says: which containers were created, in which order, how many stop signals the bot got, and what runs at the end. Each scenario has its own network without a way out, its own database and its own keys. One that fails leaves its logs in `out/`.

Limits of 10 minutes or an hour are not waited for. [silence_test.go](silence_test.go) moves the start of the release's step back in the database instead. The programs keep their real limits and intervals.

## What the stand-ins check

They refuse what AWS would refuse, as far as the Worker depends on it: a call outside the session policy that the Worker asked for, a document with another version, hash or parameters, and a caller that the public API does not name. They answer `InvocationDoesNotExist` right after a command was sent, cut output at 24,000 characters, and try a failed Lambda invocation again after one and two minutes. [standin/test_aws.py](standin/test_aws.py) tests this.

## What it does not show

- **AWS itself:** request signatures, IAM and gateway policies, ECR replication, Lambda's and Fargate's own behavior, the NFS mount, WAL archiving and the writer claim.
- **Release Tooling's module.** The test writes Beacon's settings as the module does, from the same output of `jaws core enrollment`.
- **A real bot** on a real host.
