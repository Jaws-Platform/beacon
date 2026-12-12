#!/usr/bin/env bash
# Applies the repository conventions to a repository with the GitHub CLI:
# merge methods, the squash commit format, the issue labels, the security
# settings, and the ruleset on main. Run it once CI has reported the initial
# pull request's checks, and again whenever the required checks change.
#
#   scripts/apply-repo-settings.sh [owner/repo]
#
set -euo pipefail

REPO="${1:-Jaws-Platform/beacon}"

# Every job in .github/workflows/ci.yml and pr-title.yml. Add the repository's own jobs here.
REQUIRED_CHECKS=(commitlint pr-title commitlint-rules beacon-tests)

echo "==> Merge methods, squash commit format, auto-delete head branches ($REPO)"
gh api -X PATCH "repos/$REPO" \
  -F allow_squash_merge=true \
  -F allow_rebase_merge=true \
  -F allow_merge_commit=false \
  -f squash_merge_commit_title=PR_TITLE \
  -f squash_merge_commit_message=BLANK \
  -F delete_branch_on_merge=true \
  -F allow_update_branch=true \
  > /dev/null

echo "==> Issue labels (applied by the issue forms)"
gh label create bug --repo "$REPO" --force --color d73a4a \
  --description "Something is broken" > /dev/null
gh label create enhancement --repo "$REPO" --force --color a2eeef \
  --description "A new capability or a change in behavior" > /dev/null
gh label create task --repo "$REPO" --force --color c5def5 \
  --description "Work that changes no behavior: refactor, docs, CI, tests, upkeep" > /dev/null

echo "==> Security settings"
# A read-only GITHUB_TOKEN by default, and Actions cannot create or approve
# pull requests: Release Please uses the release bot's token.
gh api -X PUT "repos/$REPO/actions/permissions/workflow" \
  -f default_workflow_permissions=read \
  -F can_approve_pull_request_reviews=false \
  > /dev/null
gh api -X PUT "repos/$REPO/vulnerability-alerts" > /dev/null
# Security updates act on the alerts, so they are turned on after them:
# Dependabot opens the pull request for an alert it can fix.
gh api -X PUT "repos/$REPO/automated-security-fixes" > /dev/null

# Secret scanning and push protection are free on public repositories only,
# and the approval setting for fork pull requests exists only there.
if [[ "$(gh api "repos/$REPO" --jq .visibility)" == "public" ]]; then
  gh api -X PATCH "repos/$REPO" \
    -f 'security_and_analysis[secret_scanning][status]=enabled' \
    -f 'security_and_analysis[secret_scanning_push_protection][status]=enabled' \
    > /dev/null
  gh api -X PUT "repos/$REPO/actions/permissions/fork-pr-contributor-approval" \
    -f approval_policy=all_external_contributors \
    > /dev/null
else
  echo "    private repository: secret scanning and the fork approval setting are skipped"
fi

echo "==> Ruleset on main"
existing_id="$(gh api "repos/$REPO/rulesets" --jq '.[] | select(.name == "main") | .id' || true)"

checks="$(printf '{ "context": "%s" },' "${REQUIRED_CHECKS[@]}")"
ruleset='{
  "name": "main",
  "target": "branch",
  "enforcement": "active",
  "bypass_actors": [],
  "conditions": { "ref_name": { "include": ["~DEFAULT_BRANCH"], "exclude": [] } },
  "rules": [
    { "type": "deletion" },
    { "type": "non_fast_forward" },
    { "type": "required_linear_history" },
    {
      "type": "pull_request",
      "parameters": {
        "required_approving_review_count": 0,
        "dismiss_stale_reviews_on_push": false,
        "require_code_owner_review": false,
        "require_last_push_approval": false,
        "required_review_thread_resolution": false,
        "allowed_merge_methods": ["squash", "rebase"]
      }
    },
    {
      "type": "required_status_checks",
      "parameters": {
        "strict_required_status_checks_policy": false,
        "do_not_enforce_on_create": false,
        "required_status_checks": ['"${checks%,}"']
      }
    }
  ]
}'

if [[ -n "$existing_id" ]]; then
  echo "$ruleset" | gh api -X PUT "repos/$REPO/rulesets/$existing_id" --input - > /dev/null
  echo "    updated ruleset $existing_id"
else
  echo "$ruleset" | gh api -X POST "repos/$REPO/rulesets" --input - > /dev/null
  echo "    created"
fi

echo "==> Environment release: deployable from main only, no reviewer"
# Release Please runs in it, and its secrets are the release App's keys
# (RELEASE_BOT_CLIENT_ID, RELEASE_BOT_PRIVATE_KEY). Main only, so no branch or
# pull request workflow reads them; no reviewer, so a merge still releases.
gh api -X PUT "repos/$REPO/environments/release" --input - >/dev/null <<'JSON'
{ "deployment_branch_policy": { "protected_branches": false, "custom_branch_policies": true } }
JSON
has_main="$(gh api "repos/$REPO/environments/release/deployment-branch-policies" \
  --jq '[.branch_policies[] | select(.name == "main")] | length')"
if [[ "$has_main" == "0" ]]; then
  gh api -X POST "repos/$REPO/environments/release/deployment-branch-policies" \
    -f name=main -f type=branch >/dev/null
  echo "    added the main branch policy"
fi

echo "==> Environment publish: deployable from main only, no reviewer"
# The ECR Public publishing role (Jaws-Platform/jaws, release-infra/) trusts
# this environment alone. Its variables are PUBLISH_ROLE_ARN and
# PUBLIC_REGISTRY, set by the owner after applying release-infra/.
gh api -X PUT "repos/$REPO/environments/publish" --input - >/dev/null <<'JSON'
{ "deployment_branch_policy": { "protected_branches": false, "custom_branch_policies": true } }
JSON
has_main="$(gh api "repos/$REPO/environments/publish/deployment-branch-policies" \
  --jq '[.branch_policies[] | select(.name == "main")] | length')"
if [[ "$has_main" == "0" ]]; then
  gh api -X POST "repos/$REPO/environments/publish/deployment-branch-policies" \
    -f name=main -f type=branch >/dev/null
  echo "    added the main branch policy"
fi

echo "==> Done. Verify at https://github.com/$REPO/settings/rules"
