# JAWS Beacon High-Level Architecture Design

**As of 11 December 2026 (Mountain time).** Beacon runs the release control plane in an existing AWS account selected by the customer as Tooling. One installation can serve several projects. Each enrolled project has its own Worker and execution scope. Workload accounts own their registries, deployment roles and running services. The diagram shows the released bundled PostgreSQL profile with managed egress and optional hosted CI admission.

![Beacon control plane, public and private request paths, outbound NAT, and workload-account release flow](JAWS-Beacon-Architecture.svg)

The controller's source layout, runtime modes and tests are described in [Beacon controller design](controller-design.md).

## Installation profiles

| Choice | Released behavior |
| --- | --- |
| Bundled PostgreSQL | One private ECS Fargate service with one task when started. The task runs the Beacon API and controller together in one container, alongside guarded PostgreSQL. The paused install starts with a desired count of zero and Workers at zero concurrency. Read access, writer startup and dispatch have separate controls. |
| Managed or existing Tooling network | The managed foundation uses a public NAT subnet and a private subnet in one Availability Zone. The existing-network profile binds customer-provided private subnets and verified outbound routes, which may use existing NAT or centralized egress. The PostgreSQL module takes the network, private API endpoint and Cloud Map namespace as inputs. |
| Private-only or hosted CI | The private REST API is part of the PostgreSQL profile. Hosted CI adds a separate regional public REST API when at least one publisher opts in. Both use the same Lambda proxy and Beacon task. |
| Legacy DynamoDB | The v0.6.1 root module still offers the earlier Beacon task, DynamoDB table and project Workers. The paired PostgreSQL task and the API topology shown here belong to the PostgreSQL submodule. A legacy installation keeps its existing state authority until a verified handoff. |

[Released PostgreSQL module][postgres] · [Released foundation][foundation] · [Released root module][legacy]

## Request paths and trust boundaries

- **Hosted CI.** The publisher signs `POST /v1/projects/{project}/operations` with AWS SigV4. Regional API Gateway checks IAM and the exact project and publisher role. Its Lambda invocation grant is scoped to the API, stage, method and resource. The public API exposes only the opted-in project submission methods.
- **Operators and Workers.** A VPC-connected client reaches the private REST API over HTTPS through the `execute-api` interface VPC endpoint. The endpoint security group, endpoint policy, API resource policy and AWS IAM govern access. Operators use their granted project routes. Workers use signed project reads and, when armed, explicit IAM-authenticated claim and report methods. The private API scopes its proxy invocation grants to the API, stage, method and route. Private-only CI uses the same private entry point with its own submission grant.
- **Shared origin.** The VPC-attached Lambda proxy checks the configured API and stage, and checks the endpoint ID on private requests. It forwards the gateway-authenticated principal over mutual TLS to the task's private Cloud Map name. It constructs the identity header from API Gateway context. Client roles must be denied direct proxy invocation. The task's origin security group admits TCP 8443 only from the proxy security group. Beacon enforces immutable IAM role IDs and project grants, including the publisher's enrolled deployment, ECR source and policy revision.
- **Outbound egress.** In the managed profile, the private subnet's IPv4 default route goes to the zonal NAT gateway and Elastic IP in the public subnet. The public subnet's default route goes to the VPC internet gateway. This supplies HTTPS egress for dependencies such as ECR, S3, Secrets Manager and CloudWatch Logs where private endpoints are not used. Inbound API traffic uses the two gateway paths above.

The JAWS Console dashboard is a future Beacon API client using the signed-in user's project permissions. [Private API and IAM][private-api] · [Private route definitions][private-routes] · [Public API][public-api] · [Proxy source][proxy] · [Managed routes][managed-network]

## Installed components and purpose

| Account | Components | Purpose |
| --- | --- | --- |
| Tooling | ECS cluster, private Fargate service, task roles and Cloud Map service | Run the paired task without a public IP and register its private address. The execution role handles image pulls, secret injection and log delivery. Both containers share the task role. |
| Tooling | Private REST API, interface endpoint and security group, optional regional REST API, shared proxy Lambda | Enforce the two entry paths and relay authorized calls to the shared origin. The endpoint and namespace can come from an owner-managed foundation. |
| Tooling | One image-based Lambda and IAM role per enrolled project | Perform bounded actions with the project identity. A reviewed route can use an exact numbered Worker version and a scoped workload-role grant. |
| Tooling | Retained S3 Files access point and linked bucket, versioned S3 writer fence and backup archive | Preserve PostgreSQL data across task replacement, control writer ownership, and support independent recovery. |
| Tooling | Private ECR, versioned S3 proxy package, Secrets Manager, CloudWatch Logs, protected OpenTofu state | Supply pinned runtime artifacts, TLS and database credentials, service logs and a separately locked infrastructure record. The installer can bind existing resources. |
| Workload accounts | Stage-local ECR, CI publisher role in the entry account, scoped stage deployment roles, targets and their configuration | Own the deployable images and runtime effects. The released private SSM qualification targets an enrolled EC2 instance using pinned Observe, Apply and OfflineSmoke documents. |

**Database ownership.** Beacon is the operational database client and connects over task loopback. PostgreSQL has no network-facing port. Regular startup verifies the retained hard NFS mount, installation marker and PostgreSQL system identity in reopen mode. A separate owner bootstrap initializes empty storage. Before running, PostgreSQL conditionally creates a grant in the versioned S3 fence bucket. The runtime cannot clear the grant. The owner proves the old task stopped and PostgreSQL shut down cleanly, conditionally clears the exact grant while preserving history, then starts and verifies the replacement. One desired task alone is insufficient. Protected base backups and archived WAL support an independent restore. Dispatch stays paused until restored state is reconciled with outstanding provider actions. [Task definition][runtime] · [PostgreSQL startup guard][storage-guard]

## From image to promotion

1. **Publish and submit.** Project CI builds once. For GitHub Actions, OIDC exchanges the enrolled protected repository identity for short-lived AWS credentials. CI pushes to the entry workload account's immutable ECR repository, reads back the exact digest, and submits it with evidence references and a stable idempotency key. On a controller that supports and admits the binding, Beacon commits the request and returns a durable operation ID. CI can then exit. Replaying the same intent returns the existing operation, while conflicting reuse is rejected.
2. **Qualify.** Beacon finds due work and wakes the enrolled Worker. The Worker verifies policy and evidence, claims the attempt over the private API, then assumes the exact target-account role for a bounded action. It reports observations and evidence to Beacon. Approval issuers have separate grants. After an uncertain response the Worker reconciles the original attempt before retrying. For the released private SSM qualification, it applies the candidate through pinned SSM documents and verifies the running digest and offline smoke result.
3. **Hold and promote.** Beacon v0.6.0 can register a held successor stage on the original operation. It binds the same digest and passing evidence to the reviewed destination and policy. Registration leaves the completed qualification intact and schedules no Worker wake. A later stage needs a qualified execution and recovery route plus its configured tests, bake and approvals. For cross-account promotion, that route must copy the original image and verify the destination digest and required platform manifest before deploying. Each stage uses its own repository and configuration.

The governed promotion implementation is in the Beacon v0.7.0 source release (`e81507fdb0113f3cc1704e90e40b709d82863ded`) and Worker main (`03d3f3c4bc4020038515a9a6ad16c1d73dc8d7c0`). It uses an owner-signed authorization, the existing private claim and report routes, an exact numbered Worker, and pinned Systems Manager Automation runbooks for forward and recovery actions. Live execution requires a compatible Worker release, qualified installation bindings and stage approval. The verified deployment baseline uses Beacon v0.6.0 for held-stage registration. [Beacon implementation](https://github.com/Jaws-Platform/beacon/blob/v0.7.0/README.md#governed-promotion-execution) · [Worker implementation](https://github.com/Jaws-Platform/worker/blob/03d3f3c4bc4020038515a9a6ad16c1d73dc8d7c0/README.md#governed-promotion-execution)

[Released publisher module][publisher] · [Private SSM qualification][private-ssm] · [Held stage registration][held-stage]

## Source revisions

| Scope | Revision |
| --- | --- |
| Tooling topology and private API methods | Release Tooling **v0.6.1**, `c8d14f9ec69005c26c7aedb2d73a75725c9dbf21`, includes the hosted CI edge introduced in **v0.6.0**, `8f2e534d1fb21accdfbfc71eae74a347800503e9`. [Tagged source][tooling-tag] · [Public API][public-api] · [Private route definitions][private-routes] |
| Controller and supported qualification | Beacon **v0.6.0**, `bd0c839f4e1239a94a8a354733b9937fb3d43cdb`, includes held-stage registration and the private SSM admission introduced in **v0.5.0**. Worker **v0.4.0**, `c99e086e7757623de43a82c52978ecb13bc95219`, supports the single-target SSM qualification. [Controller release][beacon-release] · [Worker release][worker-release] |

When updating this reference, record the new as-of date, compare the exact tagged controller, Worker and Release Tooling sources, and update the document and diagram together.

[tooling-tag]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/tree/v0.6.1
[legacy]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/README.md
[foundation]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/foundation/README.md
[managed-network]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/foundation/managed-network.tf
[postgres]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/postgresql/README.md
[runtime]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/postgresql/runtime.tf
[private-api]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/postgresql/api.tf
[public-api]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/postgresql/public-api.tf
[proxy]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/postgresql/proxy.py
[publisher]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/ci-publisher/README.md
[storage-guard]: https://github.com/Jaws-Platform/beacon/blob/v0.6.0/postgres/start.sh
[private-routes]: https://github.com/Jaws-Platform/terraform-aws-release-tooling/blob/v0.6.1/modules/postgresql/private-api-routes.tf
[beacon-release]: https://github.com/Jaws-Platform/beacon/releases/tag/v0.6.0
[worker-release]: https://github.com/Jaws-Platform/worker/releases/tag/v0.4.0
[held-stage]: https://github.com/Jaws-Platform/beacon/blob/v0.6.0/README.md#held-promotion-registration
[private-ssm]: https://github.com/Jaws-Platform/beacon/blob/v0.6.0/README.md#private-ssm-qualification
