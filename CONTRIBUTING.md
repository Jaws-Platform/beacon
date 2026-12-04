# Contributing to Beacon

Beacon schedules checks for enrolled releases. Core installs the Tooling resources and binds each project to a worker. Keep customer bindings, credentials and migration receipts private. [Runtime and acceptance test](README.md) · [Repository conventions v0.5.0](https://github.com/JWall-Engineering/repository-template/blob/v0.5.0/repository-conventions.md)

## Local checks

Install Node.js 24, pre-commit, Make, Python 3.9 or later, and Docker with support for Linux/amd64 containers. From a checkout, run

```sh
npm ci
pre-commit install --hook-type commit-msg
npm test
make test
```

The optional commit-message hook uses the same commitlint rules as CI. The Node suite tests those rules, the scopes table, sample commit messages and the full commit pins on GitHub Actions. The Docker suite builds the controller, runs its unit tests and exercises a restart with DynamoDB Local and a fake Lambda endpoint.

## Commits

Use one Conventional Commit header of the form `type(scope): subject`. Limit the header to 100 characters. Write the subject in the lowercase imperative and omit the trailing period. Mark a breaking change with `!`, for example `feat(controller)!: change the wake payload`. Dependabot's generated `chore(deps): Bump ...` subject is accepted.

The only optional content after the header is a blank line and one or more `Co-authored-by: Name <email>` trailers. Describe the reasoning in the pull request.

The allowed types are `feat`, `fix`, `perf`, `revert`, `docs`, `refactor`, `test`, `build`, `ci`, `style` and `chore`.

### Scopes

Choose one scope. The table follows the order of `SCOPES` in the commitlint configuration.

| Scope | Covers |
| --- | --- |
| `controller` | Release scheduling, worker dispatch and runtime image |
| `workflows` | CI workflows and Dependabot configuration |
| `repo` | Repository documentation, contribution rules and tooling |
| `deps` | Dependency updates |
| `release` | Release Please configuration and release pull requests |

## Issues and pull requests

Open a Bug, Feature or Task using the repository's issue forms. Link the issue with `Closes #<number>` in the pull request when applicable.

Use a feature branch and a pull request for changes to `main`. Use a valid commit header as the title, since GitHub uses it as the squash commit title. Fill in Summary, Why, Changes, Verification and Checklist. Include the commands you ran and their observed results. [Pull request template](.github/pull_request_template.md)

| Required check | What it verifies |
| --- | --- |
| `commitlint` | Every commit in the pull request range. Dependabot updates use a squash merge under their checked title. |
| `pr-title` | The current title passes the commit rules, including after a title edit. |
| `commitlint-rules` | Local commitlint rules, scope documentation, commit fixtures and action pins pass. |
| `beacon-tests` | The controller builds and passes its unit and restart acceptance tests. |

The `main` ruleset requires the checks and a pull request, permits squash and rebase merges, keeps history linear, and blocks force pushes and branch deletion. Maintainers can apply the repository settings with `scripts/apply-repo-settings.sh Jaws-Platform/beacon`.

## Releases

Release Please opens or updates a separate release pull request from Conventional Commits on `main`. Merging that reviewed pull request creates the source release and its `vX.Y.Z` tag. Release Please maintains the changelog, version file and manifest. A feature increments the minor version, and a fix increments the patch version. Breaking changes increment the minor version while Beacon is on `0.x`.

The workflow uses the organization's release App through `RELEASE_BOT_CLIENT_ID` and `RELEASE_BOT_PRIVATE_KEY` in the `release` environment, which permits deployments from `main`. Image publication has a separate qualification milestone.
