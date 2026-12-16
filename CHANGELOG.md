# Changelog

## [0.15.1](https://github.com/Jaws-Platform/beacon/compare/v0.15.0...v0.15.1) (2026-12-16)


### Bug Fixes

* **controller:** fail a release whose container restarted between two looks ([#59](https://github.com/Jaws-Platform/beacon/issues/59)) ([60d3196](https://github.com/Jaws-Platform/beacon/commit/60d31969a07b7668835139b58280630d880df993))

## [0.15.0](https://github.com/Jaws-Platform/beacon/compare/v0.14.0...v0.15.0) (2026-12-15)


### ⚠ BREAKING CHANGES

* **controller:** remove the canary, ssm routes and held promotions ([#56](https://github.com/Jaws-Platform/beacon/issues/56))

### Features

* **controller:** remove the canary, ssm routes and held promotions ([#56](https://github.com/Jaws-Platform/beacon/issues/56)) ([d6bef38](https://github.com/Jaws-Platform/beacon/commit/d6bef38d53acbb6ec68ba4a447dee5386afc94d7))

## [0.14.0](https://github.com/Jaws-Platform/beacon/compare/v0.13.0...v0.14.0) (2026-12-14)


### Features

* **controller:** run releases through the stages of their pipeline ([#53](https://github.com/Jaws-Platform/beacon/issues/53)) ([3cc0f80](https://github.com/Jaws-Platform/beacon/commit/3cc0f805ee47ec9b678b02a9deb3243e81aa47e2))

## [0.13.0](https://github.com/Jaws-Platform/beacon/compare/v0.12.0...v0.13.0) (2026-12-14)


### Features

* **controller:** serve private gpu operations with versioned storage and project wakes ([#51](https://github.com/Jaws-Platform/beacon/issues/51)) ([11f0a5a](https://github.com/Jaws-Platform/beacon/commit/11f0a5a8180ec940262c23083245419d939c11c6))

## [0.12.0](https://github.com/Jaws-Platform/beacon/compare/v0.11.0...v0.12.0) (2026-12-14)


### Features

* **controller:** persist and orchestrate managed gpu operations ([89bfc5f](https://github.com/Jaws-Platform/beacon/commit/89bfc5f94c060823502bc58500e2a07aa54db4eb))

## [0.11.0](https://github.com/Jaws-Platform/beacon/compare/v0.10.3...v0.11.0) (2026-12-13)


### Features

* **controller:** add bounded GPU campaign and recovery decisions ([1252093](https://github.com/Jaws-Platform/beacon/commit/12520935ed5a9d3c330bb3ce5d3ee379a73e155c))

## [0.10.3](https://github.com/Jaws-Platform/beacon/compare/v0.10.2...v0.10.3) (2026-12-13)


### Bug Fixes

* **repo:** keep image declarations under .jaws and out of npm archives ([#45](https://github.com/Jaws-Platform/beacon/issues/45)) ([badaa66](https://github.com/Jaws-Platform/beacon/commit/badaa660d1be8b383c0f3501d883b5e3b9ca5cf3))

## [0.10.2](https://github.com/Jaws-Platform/beacon/compare/v0.10.1...v0.10.2) (2026-12-12)


### Bug Fixes

* **controller:** add ca roots to the postgresql image for the storage helper ([#41](https://github.com/Jaws-Platform/beacon/issues/41)) ([dbbf77b](https://github.com/Jaws-Platform/beacon/commit/dbbf77ba16c534d8e32cbd4d8cd8150d9f386a77))

## [0.10.1](https://github.com/Jaws-Platform/beacon/compare/v0.10.0...v0.10.1) (2026-12-12)


### Bug Fixes

* **deps:** bump golang from 1.26.10 to 1.27.4 ([#37](https://github.com/Jaws-Platform/beacon/issues/37)) ([c8cf772](https://github.com/Jaws-Platform/beacon/commit/c8cf7725fa015d706f25c6ebeb5cc525f588aa66))
* **deps:** bump postgres from `424e79b` to `868b5ee` ([#30](https://github.com/Jaws-Platform/beacon/issues/30)) ([36e58bc](https://github.com/Jaws-Platform/beacon/commit/36e58bcd53e6e45f4358e2a3dc25585574d9dede))

## [0.10.0](https://github.com/Jaws-Platform/beacon/compare/v0.9.1...v0.10.0) (2026-12-12)


### Features

* **controller:** rewrite the controller as one go executable ([#35](https://github.com/Jaws-Platform/beacon/issues/35)) ([55e4b91](https://github.com/Jaws-Platform/beacon/commit/55e4b911667f976b721ff6a7c6c86a9dcd2a018a))

## [0.9.1](https://github.com/Jaws-Platform/beacon/compare/v0.9.0...v0.9.1) (2026-12-12)


### Bug Fixes

* **controller:** return the latest promotion in operation status ([870d87a](https://github.com/Jaws-Platform/beacon/commit/870d87a95a7f5709866b9099c2b05d1cb3f6ecdc))

## [0.9.0](https://github.com/Jaws-Platform/beacon/compare/v0.8.1...v0.9.0) (2026-12-12)


### Features

* **controller:** admit a signed retry after reconciled recovery ([eaf31c2](https://github.com/Jaws-Platform/beacon/commit/eaf31c22ee501d385884dd6e7dfc18131eef36ef))

## [0.8.1](https://github.com/Jaws-Platform/beacon/compare/v0.8.0...v0.8.1) (2026-12-11)


### Bug Fixes

* **controller:** guard the postgres storage major version ([#27](https://github.com/Jaws-Platform/beacon/issues/27)) ([2202f30](https://github.com/Jaws-Platform/beacon/commit/2202f300c69408d848e87edb45a97f2e233425c6))

## [0.8.0](https://github.com/Jaws-Platform/beacon/compare/v0.7.0...v0.8.0) (2026-12-11)


### Features

* **controller:** bind promotion to configured policy evidence ([#25](https://github.com/Jaws-Platform/beacon/issues/25)) ([806fd57](https://github.com/Jaws-Platform/beacon/commit/806fd57b684901905e67db6aebca96b7f2310bff))

## [0.7.0](https://github.com/Jaws-Platform/beacon/compare/v0.6.0...v0.7.0) (2026-12-11)


### Features

* **controller:** run approved held promotion stages ([#23](https://github.com/Jaws-Platform/beacon/issues/23)) ([c79ab02](https://github.com/Jaws-Platform/beacon/commit/c79ab02a5ba104ae4f5d42661e0ddabbecf8168a))


### Bug Fixes

* **workflows:** recover tagged tooling image publication ([#21](https://github.com/Jaws-Platform/beacon/issues/21)) ([ca3b2ec](https://github.com/Jaws-Platform/beacon/commit/ca3b2ecc969cded1aefc54a3ed53da0d4255407c))

## [0.6.0](https://github.com/Jaws-Platform/beacon/compare/v0.5.0...v0.6.0) (2026-12-11)


### Features

* **controller:** register held production stages ([#19](https://github.com/Jaws-Platform/beacon/issues/19)) ([beb0a33](https://github.com/Jaws-Platform/beacon/commit/beb0a33fe8499d6eaa89b88f143406319b849935))

## [0.5.0](https://github.com/Jaws-Platform/beacon/compare/v0.4.0...v0.5.0) (2026-12-11)


### Features

* **controller:** dispatch enrolled private ssm qualifications ([a71f37a](https://github.com/Jaws-Platform/beacon/commit/a71f37a29eddde26a6daca2f869fba8863b3a857))

## [0.4.0](https://github.com/Jaws-Platform/beacon/compare/v0.3.0...v0.4.0) (2026-12-10)


### Features

* **controller:** admit enrolled CI image publications ([3fdc305](https://github.com/Jaws-Platform/beacon/commit/3fdc305c7798800389b9e0c5055ca5aab4712225))

## [0.3.0](https://github.com/Jaws-Platform/beacon/compare/v0.2.0...v0.3.0) (2026-12-09)


### Features

* **controller:** reserve one private canary wake ([210e727](https://github.com/Jaws-Platform/beacon/commit/210e7273ee80562de74644ccccb1b069736ba484))

## [0.2.0](https://github.com/Jaws-Platform/beacon/compare/v0.1.0...v0.2.0) (2026-12-07)


### Features

* **controller:** add paused private postgresql api ([771d424](https://github.com/Jaws-Platform/beacon/commit/771d424e09c66318d9c2a8aee0f8f6878dc8fc30))

## 0.1.0 (2026-12-04)


### Features

* **controller:** wake due project workers after restart ([#1](https://github.com/Jaws-Platform/beacon/issues/1)) ([9520690](https://github.com/Jaws-Platform/beacon/commit/95206907464e8d863f97b63a3cdd0e37e1dd4ce4))
