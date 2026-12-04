// Finds the actions and reusable workflows a workflow file references by a
// tag or a branch instead of a full commit SHA. A tag or a branch can be moved
// to other code; a commit cannot (repository-conventions.md, "CI baseline").

// A `uses` key where YAML allows one: at the start of a line, after a step's
// dash, or inside a one-line step, after `{` or `,`.
const USES = /(?:^\s*(?:-\s+)?|[{,]\s*)["']?uses["']?\s*:\s*(.*)$/;
const FULL_SHA = /^[0-9a-f]{40}$/;

// Splits what follows `uses:` into the reference, without its quotes, and the
// comment at the end of the line. In a one-line step the reference ends at the
// next `,` or `}`.
function parse(value) {
  const hash = value.search(/(^|\s)#/);
  const body = (hash === -1 ? value : value.slice(0, hash)).trim();
  const comment = hash === -1 ? "" : value.slice(hash).replace(/^\s*#/, "").trim();
  return { uses: /^(['"]?)([^'"\s,}]*)\1/.exec(body)[2], comment };
}

// Every reference in a workflow's or an action's text that is not pinned, as
// { line, uses, problem }: `not-a-commit-sha`, or `no-version-comment` for a
// SHA with no version beside it, which nobody, Dependabot included, can read.
// A `uses` it cannot make sense of is reported, never skipped.
export function unpinnedUses(text) {
  const findings = [];
  text.split("\n").forEach((content, index) => {
    if (/^\s*#/.test(content)) return;
    const match = USES.exec(content);
    if (!match) return;
    const { uses, comment } = parse(match[1]);
    if (uses.startsWith("./")) return;
    const ref = uses.slice(uses.lastIndexOf("@") + 1);
    if (!FULL_SHA.test(ref)) {
      findings.push({ line: index + 1, uses, problem: "not-a-commit-sha" });
    } else if (comment === "") {
      findings.push({ line: index + 1, uses, problem: "no-version-comment" });
    }
  });
  return findings;
}
