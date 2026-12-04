import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

import { unpinnedUses } from "./pinned-actions.mjs";

// Forty hex characters: the shape of a full commit SHA. Not a real commit.
const SHA = "0123456789abcdef0123456789abcdef01234567";

const found = (...lines) => unpinnedUses(["jobs:", ...lines].join("\n"));
const problems = (...lines) => found(...lines).map((finding) => finding.problem);

test("rejects an action at a tag", () => {
  assert.deepEqual(problems("      - uses: actions/checkout@v7"), ["not-a-commit-sha"]);
  assert.deepEqual(problems("      - uses: astral-sh/setup-uv@v10.4.0"), ["not-a-commit-sha"]);
});

test("rejects an action at a branch", () => {
  assert.deepEqual(problems("      - uses: dtolnay/rust-toolchain@stable"), ["not-a-commit-sha"]);
  assert.deepEqual(problems("      - uses: pypa/gh-action-pypi-publish@release/v1"), ["not-a-commit-sha"]);
});

test("rejects a shortened SHA", () => {
  assert.deepEqual(problems("      - uses: actions/checkout@0123456 # v7.0.0"), ["not-a-commit-sha"]);
});

test("reports the line and the reference of each one", () => {
  const findings = found("  ci:", "    steps:", "      - uses: actions/checkout@v7", "      - uses: actions/setup-node@v7");
  assert.deepEqual(
    findings.map(({ line, uses }) => ({ line, uses })),
    [
      { line: 4, uses: "actions/checkout@v7" },
      { line: 5, uses: "actions/setup-node@v7" },
    ],
  );
});

test("accepts an action or a workflow inside the repository", () => {
  assert.deepEqual(problems("      - uses: ./.github/actions/setup"), []);
  assert.deepEqual(problems("      - uses: ./.github/workflows/build.yml"), []);
});

test("rejects another repository's workflow at live", () => {
  assert.deepEqual(
    problems("      - uses: someone/else/.github/workflows/site-plan.yml@live"),
    ["not-a-commit-sha"],
  );
});

test("accepts a full commit SHA with its version beside it", () => {
  assert.deepEqual(problems(`      - uses: actions/checkout@${SHA} # v7.0.0`), []);
  assert.deepEqual(problems(`      - uses: Homebrew/actions/setup-homebrew@${SHA} # 2026.11.23.1`), []);
});

test("rejects a full commit SHA with no version beside it", () => {
  assert.deepEqual(problems(`      - uses: actions/checkout@${SHA}`), ["no-version-comment"]);
  assert.deepEqual(problems(`      - uses: actions/checkout@${SHA} #`), ["no-version-comment"]);
});

test("reads a uses that follows a step's name", () => {
  assert.deepEqual(problems("      - name: Check out", "        uses: actions/checkout@v7"), ["not-a-commit-sha"]);
});

test("reads a job that calls a reusable workflow", () => {
  assert.deepEqual(problems("  build:", "    uses: octo-org/tools/.github/workflows/build.yml@v2"), ["not-a-commit-sha"]);
});

test("reads a quoted reference, and reports it without its quotes", () => {
  assert.deepEqual(found('      - uses: "actions/checkout@v7"')[0].uses, "actions/checkout@v7");
  assert.deepEqual(problems(`      - uses: 'actions/checkout@${SHA}' # v7.0.0`), []);
});

test("ignores a line that is commented out", () => {
  assert.deepEqual(problems("      # - uses: actions/checkout@v7"), []);
});

test("reads a step written on one line", () => {
  assert.deepEqual(problems("      - { uses: actions/checkout@v7 }"), ["not-a-commit-sha"]);
  const [finding] = found("      - { name: Check out, uses: actions/checkout@v7, with: { fetch-depth: 0 } }");
  assert.deepEqual(finding, { line: 2, uses: "actions/checkout@v7", problem: "not-a-commit-sha" });
  assert.deepEqual(problems(`      - { uses: actions/checkout@${SHA} } # v7.0.1`), []);
});

test("reads a quoted key", () => {
  assert.deepEqual(problems('      - "uses": actions/checkout@v7'), ["not-a-commit-sha"]);
});

test("does not read a script's text that mentions uses", () => {
  assert.deepEqual(problems('          echo "this step uses: nothing at all"'), []);
});

// The workflows GitHub runs, and the actions this repository defines.
const ROOT = fileURLToPath(new URL("../../", import.meta.url));
const workflowAndActionFiles = () =>
  readdirSync(path.join(ROOT, ".github"), { recursive: true })
    .map((file) => path.join(".github", file))
    .filter((file) => /^\.github\/(workflows\/[^/]+|actions\/.+\/action)\.ya?ml$/.test(file))
    .sort();

test("every action this repository's workflows use is pinned to a commit", () => {
  const files = workflowAndActionFiles();
  assert.notEqual(files.length, 0, "found no workflow files to check");
  const unpinned = files.flatMap((file) =>
    unpinnedUses(readFileSync(path.join(ROOT, file), "utf8")).map(
      ({ line, uses, problem }) => `${file}:${line} ${uses} (${problem})`,
    ),
  );
  assert.deepEqual(unpinned, []);
});
