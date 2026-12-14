# Rehearsal

Runs the released programs of a JAWS installation together on one machine, without an AWS account, and takes releases through the ways they can end. Run it before a live window, and after a component's release.

```sh
make rehearsal
```

It needs Go, Docker and Python 3. The first run downloads the programs. A run takes about 20 minutes on an ARM machine. The Beacon and Worker images exist for ARM64 only, so any other machine needs emulation. `make` keeps a Mac with a power cable awake: the programs' limits go on while a computer sleeps, and then releases end that should not. To run one scenario:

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

By what happened on the hosts, and then by what Beacon says: which containers were created, in which order, how many stop signals the bot got, and what runs at the end. A scenario with a fault also checks that a program met the fault. Each scenario has its own network without a way out, its own database and its own keys. One that fails leaves its logs in `out/`.

Limits of 10 minutes, an hour or longer are not waited for. [silence_test.go](silence_test.go) moves the start of the release's step back in the database instead.

**Three values are smaller than in an installation,** so that a run ends: the healthy period (40 seconds in most scenarios), the adapter's wait for a new container to become ready (1 second in place of 90), and in four scenarios the time that the adapter waits for a game (20 seconds in place of 2 hours). The programs' own intervals and limits are the real ones.

## What the stand-ins check

They refuse what AWS would refuse, as far as the programs depend on it: a call outside the session policy that the Worker asked for, a document with another version, hash or parameters, and a route that Release Tooling's gateway policies do not give to the caller. They answer `InvocationDoesNotExist` right after a command was sent, cut output at 24,000 characters, and try a failed Lambda invocation again after one and two minutes. [standin/test_aws.py](standin/test_aws.py) tests this.

## What it does not show

- **AWS itself:** request signatures, IAM and gateway policies, ECR replication, the real error code for each mistake, and limits such as the document's own timeout. Apply's document ends after an hour while the host goes on.
- **A Beacon or PostgreSQL that dies on Fargate.** There both containers end together, and the new task needs the writer claim that the owner clears. Here each program starts again alone. The NFS mount and WAL archiving are left out too.
- **The upgrade of an existing database.** `tests/image` tests the PostgreSQL image's start for that.
- **Release Tooling's module.** The test writes Beacon's and the Worker's settings as the module does, from the same output of `jaws core enrollment`.
- **The macOS keychain.** Approvals here use a key file.
- **A real bot** on a real host.

Not rehearsed, and covered by tests of Beacon alone: a host that goes silent during a check or a restore, and an enrollment that changes during a restore.
