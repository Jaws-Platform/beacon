GO ?= go

.PHONY: image postgres-image fixture-image check-go unit acceptance rehearsal parity openapi check-openapi test

image:
	docker build --platform linux/amd64 --tag jaws-beacon:local .

postgres-image:
	docker build --platform linux/amd64 --file Dockerfile.postgres --tag jaws-beacon-postgres:local .

fixture-image:
	docker build --platform linux/amd64 --file tests/image/Dockerfile.fixture --tag jaws-beacon-fixture:local .

check-go:
	@sh scripts/check-gofmt.sh
	$(GO) mod tidy -diff
	$(GO) mod verify
	$(GO) vet ./...
	$(GO) vet -tags image ./tests/image/
	$(GO) vet -tags rehearsal ./tests/rehearsal/

# Unit tests, PostgreSQL tests and the black-box process suite. Without
# BEACON_TEST_POSTGRES_URL a disposable PostgreSQL container is started.
unit:
	bash tests/postgres_major.sh
	BEACON_TEST_REQUIRE_POSTGRES=1 bash tests/with_postgres.sh $(GO) test $(GO_TEST_FLAGS) ./...

# The controller image as ECS runs it, with DynamoDB Local and a fake Lambda,
# and the PostgreSQL image archiving WAL to a stand-in bucket.
acceptance: image postgres-image fixture-image
	$(GO) test -tags image -count=1 ./tests/image/

# The released programs of every component together, against stand-ins for AWS.
# See tests/rehearsal/README.md. A Mac that sleeps would run into their limits.
rehearsal: AWAKE = $(shell command -v caffeinate >/dev/null && echo caffeinate -is)
rehearsal:
	cd tests/rehearsal/standin && python3 -B -m unittest test_aws
	$(AWAKE) $(GO) test -tags rehearsal -count=1 -timeout 60m -parallel 10 ./tests/rehearsal/

# The black-box suite on the Go controller, the last Python controller and
# the handoff from one to the other.
parity:
	bash tests/parity.sh

openapi:
	@for profile in local private gpu; do \
		$(GO) run ./cmd/beacon openapi $$profile > openapi/$$profile.json.new \
			&& mv openapi/$$profile.json.new openapi/$$profile.json || exit 1; \
	done

check-openapi:
	@for profile in local private gpu; do \
		$(GO) run ./cmd/beacon openapi $$profile | diff -u openapi/$$profile.json - > /dev/null \
			|| { echo "openapi/$$profile.json is out of date. Run: make openapi" >&2; exit 1; }; \
	done

test: unit acceptance
