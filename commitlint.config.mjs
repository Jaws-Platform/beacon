import onlyCoauthorTrailers from "./tools/commitlint/only-coauthor-trailers.mjs";
import singleScope from "./tools/commitlint/single-scope.mjs";
import subjectLowercase from "./tools/commitlint/subject-lowercase.mjs";

// The commit types. One closed set, identical in every repository: copy it
// unchanged and never add to it.
export const TYPES = [
  "feat",
  "fix",
  "perf",
  "revert",
  "docs",
  "refactor",
  "test",
  "build",
  "ci",
  "style",
  "chore",
];

// This repository's scopes: the only ones a commit may use. Every repository
// defines its own set. `deps` and `release` are in every set because
// Dependabot and Release Please write them. The Scopes table in
// CONTRIBUTING.md mirrors this object, in the same order; `npm test` fails if
// the two drift apart.
export const SCOPES = {
  controller: "Release scheduling, worker dispatch and runtime image",
  workflows: "CI workflows and Dependabot configuration",
  repo: "Repository documentation, contribution rules and tooling",
  deps: "Dependency updates",
  release: "Release Please configuration and release pull requests",
};

// A commit message is exactly one line, `type(scope): subject`, of at most
// 100 characters. The only thing allowed after it is a blank line followed by
// `Co-authored-by: Name <email>` trailers. Detail belongs in the pull request.
export default {
  extends: ["@commitlint/config-conventional"],
  plugins: [
    {
      rules: {
        "only-coauthor-trailers": onlyCoauthorTrailers,
        "single-scope": singleScope,
        "subject-lowercase": subjectLowercase,
      },
    },
  ],
  // Do not silently skip merge, fixup or revert messages: history is linear
  // and every commit on main is a Conventional Commit.
  defaultIgnores: false,
  rules: {
    "header-max-length": [2, "always", 100],
    "type-enum": [2, "always", TYPES],
    "scope-enum": [2, "always", Object.keys(SCOPES)],
    "scope-empty": [2, "never"],
    "single-scope": [2, "always"],
    // Lowercase subjects, except Dependabot's fixed `chore(deps): Bump ...`.
    "subject-case": [0],
    "subject-lowercase": [2, "always"],
    "only-coauthor-trailers": [2, "always"],
    // The local rule above is the authority on everything after the header;
    // the built-in body and footer rules would only produce duplicates.
    "body-max-line-length": [0],
    "footer-max-line-length": [0],
    "body-leading-blank": [0],
    "footer-leading-blank": [0],
  },
};
