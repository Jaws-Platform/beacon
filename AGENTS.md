# Rules for coding agents

Work on a branch and open a pull request against `main`. Keep history linear by squash or rebase merging. The project follows the same template as JAWS Core and Contract. [Repository conventions v0.5.0](https://github.com/JWall-Engineering/repository-template/blob/v0.5.0/repository-conventions.md) · [Contributing](CONTRIBUTING.md)

- Use a one-line `type(scope): subject` commit header of at most 100 characters. Use a lowercase imperative subject without a trailing period. Choose a type and exactly one scope from `commitlint.config.mjs`. Mark breaking changes with `!` before the colon.
- After the header, only a blank line followed by `Co-authored-by: Name <email>` trailers is permitted. Put the rationale and verification evidence in the pull request.
- Use a valid commit header as the pull request title. Complete Summary, Why, Changes, Verification and Checklist in the pull request template.
- Run `npm ci`, `npm test`, `make check-go check-openapi` and `make test` before opening the pull request.
- Beacon is one Go executable. Keep decisions in `internal/operation`, `internal/promotion` and `internal/release` deterministic and free of HTTP, SQL and AWS imports; `internal/architecture_test.go` enforces the direction. Keep SQL in `internal/postgres`, HTTP in `internal/httpapi` and AWS calls in `internal/awsadapter`. [Controller design](docs/architecture/controller-design.md)
- Preserve the v1 protocol, the `beacon_local` schema and the environment of each mode. `beacon_release` has its own version: change it only by adding to it, with a new version in `release.sql` and `internal/postgres/release.go`. After changing a route, run `make openapi` and commit the result. Do not weaken a test to pass a build.
- Keep the controller compatible with Core's enrolled partition and worker bindings. Use fictional project data and local endpoints in tests. The project worker owns claims, gate evidence and target changes.
- Route cloud infrastructure changes through JAWS. Core owns the Tooling installation.
- Release Please owns tags, `CHANGELOG.md`, `version.txt` and `.release-please-manifest.json`. Merging its separate, reviewed release pull request creates a source release.
