#!/bin/sh
# With paths, check the staged files supplied by pre-commit. CI checks the tracked Go files.
set -eu

if [ "$#" -gt 0 ]; then
    unformatted=$(gofmt -l -- "$@")
else
    unformatted=$(git ls-files -z -- '*.go' | xargs -0 gofmt -l --)
fi

if [ -n "$unformatted" ]; then
    printf 'Run gofmt -w on the following files and stage the result:\n%s\n' "$unformatted" >&2
    exit 1
fi
