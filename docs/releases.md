# Releases that Beacon runs

Beacon can take a release through every stage of its pipeline. The platform owner enrolls a deployment with a [pipeline template](https://github.com/Jaws-Platform/contract/blob/v0.22.0/docs/platform.md#define-a-service-pipeline), and the project submits each release with the pipeline it wrote out. [Controller design](architecture/controller-design.md)

**No released JAWS Worker speaks these messages yet, so do not enroll a deployment.** Without `BEACON_RELEASES`, Beacon behaves as it did before.

## What happens to a release

A submission is admitted when its pipeline fits the template. Each stage then runs these steps in this order. Prepare and deploy always run, and the others run where the pipeline has them.

| Step | What Beacon waits for |
| --- | --- |
| `prepare` | The image is in the stage's registry, and the host says what it runs now |
| `approval` | A signed approval for this attempt |
| `deploy` | The host has settled the deploy |
| `check` | The image's own check passed in the new container |
| `healthy` | The host has counted the project's `healthy_for` without a restart |
| `restore` | The host runs what it ran before. This step follows a failure after a deploy, or a cancellation |

| Status | Meaning |
| --- | --- |
| `running` | A step is in progress |
| `waiting` | An approval is needed |
| `held` | A person is needed. See the reasons below |
| `completed` | Every stage passed |
| `failed` | A step failed, and the stage went back to what it ran before. If nothing ran there before the deploy failed, nothing runs |
| `cancelled` | A person ended it |
| `superseded` | A newer release took its place while it waited |

A deployment has one open release. A new submission supersedes one that waits. Otherwise it is refused with `release_open` and the ID of the release that holds the deployment.

### Held releases

| Reason | What happened | `retry` | `cancel` |
| --- | --- | --- | --- |
| `unobserved` | No usable answer for 10 minutes | Asks again | Closes it |
| `image_missing` | The image did not reach the stage's registry within an hour | Looks again | Closes it |
| `deploy_time_limit` | The host did not settle, or never began, within the stage's limit | Keeps waiting for the same attempt | Closes it if the host never began. Otherwise refused, because the host may still be changing |
| `target_down` | Nothing runs in the stage | Restores again | Closes it |
| `restore_failed` | The host could not begin a restore for 10 minutes. The rejected image still runs | Restores again | Closes it |
| `target_changed` | Someone else changed the host after the deploy | Looks again | Closes it |
| `earlier_stage_changed` | The stage before no longer runs this image, or fails its check | Asks again | Closes it |
| `enrollment_changed` | The owner changed the enrollment while the release was open | Refused | Closes it |
| `approval_invalid`, `approval_expired`, `approval_mismatch` | The Worker asks for an approval that the template does not have. Correct the enrollment | Asks again | Closes it |

Closing a held release does not touch a host. Read `host` in the stage first: it is what the host last answered, and a rejected image may still run. Cancelling during `check` or `healthy` restores the stage first. Cancelling during a deploy is refused with `deploy_in_progress`, unless the host never began it and can no longer receive it. Cancelling during a restore is refused with `restore_in_progress`.

If the host changed between Prepare and the deploy, Beacon prepares again with a new attempt. An approval already given no longer applies, and the release waits again with the reason `target_changed`.

## Enroll a deployment

`BEACON_RELEASES` is JSON, keyed by project and deployment. The publisher comes from `BEACON_CI_PUBLISHERS`. A change takes effect when Beacon restarts, and holds an open release whose `enrollment_digest` differs. Finish or cancel open releases before you remove a project: the API no longer shows the releases of a project without an entry.

```json
{"weather": {"release": {
  "pipeline": "weather-release",
  "template": {"stage": [
    {"name": "dev", "check": "image"},
    {"name": "prod", "approval": "platform-owner", "healthy_for": {"min": "5m", "max": "30m"}}]},
  "enrollment_digest": "sha256:0000000000000000000000000000000000000000000000000000000000000000",
  "worker_arn": "arn:aws:lambda:us-east-1:111111111111:function:weather:8",
  "deploy_seconds": {"dev": 600, "prod": 8100}}}}
```

| Member | Meaning |
| --- | --- |
| `pipeline`, `template` | The pipeline's name, and its template in the contract's normalized form |
| `enrollment_digest` | SHA-256 of the Worker's configuration. The Worker names it in every claim |
| `worker_arn` | The numbered Worker version to wake. Each deployment has its own |
| `deploy_seconds` | How long each stage's host may take to settle. Allow for the longest graceful stop |

Beacon refuses to start on an entry that it cannot honor. A project in `BEACON_RELEASES` cannot also have an SSM route, a promotion or the canary.

## API

Releases use the operation routes in [openapi/private.json](../openapi/private.json), and add `POST .../retry`. A CI publisher may read a release of its project by ID.

Three refusals carry more than a code:

| Code | Added members |
| --- | --- |
| `pipeline_does_not_fit` | `problems`, each with `field` and `message` |
| `release_open` | `operation_id`, `status`, `step` |
| `approval_mismatch` | `field`, the signed member that differs from the release |

An approval is a [`jaws.approval/1`](https://github.com/Jaws-Platform/contract/tree/v0.22.0/pipeline) envelope. The release's body holds everything it signs, including the whole `pipeline`, so that a client can compute `pipeline_digest` itself.

## Write a Worker

A wake names a project and an operation. The Worker claims with its enrollment digest, takes one bounded action and reports. A claim answers 204 when there is nothing to do. **Report within 150 seconds.** The lease lasts 3 minutes, and a report after it is refused as `stale_claim`.

| `action` | What to do |
| --- | --- |
| `prepare` | Confirm that the stage's registry has `image` at this digest, and observe the host |
| `deploy` | Observe. If the host has not begun `attempt`, check the approval, the earlier stage and that the host still names `expected_revision`, then send Apply. If the host has stopped waiting for this attempt (`uncertain`, `open`), send the same one again |
| `check` | Observe, and run the host's check |
| `observe` | Observe. `attempt` may name a restore |
| `restore` | Observe. If the host has not begun `attempt`, check that what it runs came from `deploy_attempt`, a restore of it or its `rollback-ATTEMPT`, or that it is stopped and still names `replaces_revision`. If it names `expected_revision`, send Apply in restore mode with `image`. If it names another one, send nothing: Beacon learns it from the answer. If the host has stopped waiting for this attempt, send the same one again |

**Every Apply names `expected_revision` from the instruction.** A host continues an interrupted attempt only with the revision it began with, and it does not say which that was while the attempt is open.

```json
{"claim_version": 7, "attempt": "20000000-0000-4000-8000-00000000000a", "sent": true, "refused": "",
 "host": {"state": "ready", "revision": "rev-1", "attempt": "before", "image": "sha256:0000000000000000000000000000000000000000000000000000000000000000",
          "running_seconds": 12, "outcome": "unknown"},
 "check": null}
```

All six members are required, and so are the six of `host`.

| Member | Meaning |
| --- | --- |
| `sent` | An Apply may have reached the host. True after a lost reply. False when AWS refused the request, so that a person can still cancel |
| `refused` | Empty, or why the Worker did not act: `image_missing`, `target_changed`, `not_ours`, `earlier_stage_changed`, `approval_invalid`, `approval_expired`, `approval_mismatch` |
| `check` | The verdict: `outcome` (`passed` or `failed`), `reason`, `command_id` and `evidence_digest`. Null without a verdict |

An Apply can reach the host up to a minute after it was sent. So once one may have been sent, Beacon acts on a refusal only when the host still does not know the attempt 5 minutes later. Only `target_changed` takes effect at once, because the host refuses a command that names an old revision. After a deploy limit, Beacon asks for `observe` in place of `deploy` or `restore` for the same time.

Report `host` as null when anything the action depends on gave no answer, the **earlier** stage's host included. Beacon then counts the silence, and holds the release after 10 minutes.

`host` is what the host answered before anything was sent, with only the digest of its image. `outcome` is the host's outcome for `attempt`, or empty when the host could not say. While the host is `busy` or `uncertain`, its `revision`, `attempt` and `image` are empty.

The host protocol is the one of [host adapter v0.5.0](https://github.com/Jaws-Platform/terraform-aws-jaws-lichess-bot/blob/v0.5.0/modules/container-instance/governed/README.md#what-observe-reports).

## What Beacon does not check

- **Signatures.** Beacon compares an approval with the release and stores it. Only the Worker has the approver's key.
- **What a host really runs.** Beacon decides from the Worker's reports.
- **The build check.** Project CI reports it. The check in the first stage repeats it under the platform's control.
- **Whether the service does its job.** A healthy period proves that one container kept running.

## Storage and going back

Releases live in their own PostgreSQL schema, `beacon_release`. The PostgreSQL image adds it as the database owner at every start, after the writer claim and before the server listens on TCP. If that fails, the database does not start and its data is unchanged. `beacon_local` is untouched, so an earlier Beacon and an earlier PostgreSQL image start on the same database. They do not see the releases. Finish or cancel an open release before going back.
