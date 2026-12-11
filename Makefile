.PHONY: image unit acceptance test

image:
	docker build --platform linux/amd64 --tag jaws-beacon:local .

unit: image
	bash tests/postgres_major.sh
	docker run --rm --platform linux/amd64 --network none \
		--mount "type=bind,src=$(CURDIR)/tests,dst=/tests,readonly" \
		--entrypoint python jaws-beacon:local -m unittest discover -v -s /tests

acceptance: image
	python3 tests/acceptance/restart.py

test: unit acceptance
