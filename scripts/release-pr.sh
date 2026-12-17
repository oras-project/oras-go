#!/usr/bin/env bash

# Copyright The ORAS Authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Opens the release PR for a branch, as described in RELEASING.md.
#
# Usage: scripts/release-pr.sh <branch> [--dry-run]
#
# <branch> is main or a maintenance branch such as v2. The script reads the
# branch from the local clone (origin/<branch>, or <branch> if there is no
# remote-tracking ref), so the clone needs full history and tags.
#
# It picks the next version from the latest stable tag of the branch's major
# version, drafts release notes, and prints both. Without --dry-run it then
# creates chore/release-vX.Y.Z with an empty commit and opens the
# "release: ORAS Go vX.Y.Z" PR with the "release" label. A breaking change opens an
# issue instead, since a major release is a decision for the owners.
#
# Environment:
#   GH_TOKEN            token for the GitHub API (all runs call it)
#   GITHUB_REPOSITORY   owner/repo to open the PR in (default oras-project/oras-go)
#   RELEASE_PR_REMOTE   git remote that holds the branch (default origin)
#   GITHUB_OUTPUT       if set, version, skip and reason are written to it
#   GITHUB_STEP_SUMMARY if set, the decision and notes are appended to it
#
# Requires bash, git, gh and jq.

set -euo pipefail

bot_name='oras-project-release-bot[bot]'
bot_email='362079208+oras-project-release-bot[bot]@users.noreply.github.com'
repo=${GITHUB_REPOSITORY:-oras-project/oras-go}
remote=${RELEASE_PR_REMOTE:-origin}

usage() {
  echo "usage: $0 <branch> [--dry-run]" >&2
  exit 2
}

die() {
  echo "error: $*" >&2
  exit 1
}

output() {
  echo "$1=$2"
  if [[ -n ${GITHUB_OUTPUT:-} ]]; then
    echo "$1=$2" >>"$GITHUB_OUTPUT"
  fi
}

summary() {
  if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then
    printf '%s\n' "$@" >>"$GITHUB_STEP_SUMMARY"
  fi
}

# Ends the run without a release, which is not an error.
skip() {
  output skip true
  output reason "$1"
  summary "Skipped ${branch}: $1"
  exit 0
}

branch=""
dry_run=false
for arg in "$@"; do
  case $arg in
    --dry-run) dry_run=true ;;
    -*) usage ;;
    *)
      [[ -z $branch ]] || usage
      branch=$arg
      ;;
  esac
done
[[ -n $branch ]] || usage
[[ $branch =~ ^(main|v[0-9]+)$ ]] || die "unsupported branch '$branch', expected main or vN"

if ! head=$(git rev-parse -q --verify "refs/remotes/${remote}/${branch}^{commit}") &&
  ! head=$(git rev-parse -q --verify "refs/heads/${branch}^{commit}"); then
  die "branch '$branch' not found in this clone"
fi

# The major version comes from the module path, so main needs no mapping to v3.
module=$(git show "${head}:go.mod" | sed -n 's/^module[[:space:]]*//p' | head -n 1)
major=${module##*/}
[[ $major =~ ^v[2-9]$|^v[1-9][0-9]+$ ]] || die "cannot derive a major version from module '$module'"

# --match keeps tags of other majors out, since v2 tags can be reachable from main.
prev=$(git describe --tags --abbrev=0 --match "${major}.*" --exclude '*-*' "$head" 2>/dev/null) ||
  die "no stable ${major}.x tag is reachable from $branch"
[[ $prev =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]] || die "latest tag '$prev' is not vX.Y.Z"
prev_major=${BASH_REMATCH[1]} prev_minor=${BASH_REMATCH[2]} prev_patch=${BASH_REMATCH[3]}

# First parent only: main and v2 are squash-merged, and each security fix from an
# advisory fork is a single "Merge commit from fork" whose second parent is not
# part of the release history on its own.
commits=$(git log --first-parent --format='%H %s' "${prev}..${head}" |
  grep -Ev '^[0-9a-f]+ chore: prepare release v[0-9]' || true)
[[ -n $commits ]] || skip "no commits on $branch since $prev"

count=$(grep -c . <<<"$commits")
short() { git rev-parse --short "$1"; }

# Lines of "<sha> <subject>", rendered as "- <short sha> <subject>".
list() {
  local sha subject
  while read -r sha subject; do
    [[ -n $sha ]] || continue
    echo "- $(short "$sha") ${subject}"
  done <<<"$1"
}

open_prs=$(gh api --paginate "repos/${repo}/pulls?state=open&base=${branch}&per_page=100" \
  --jq '.[] | select(.title | test("^release:")) | "#\(.number) \(.title)"')
[[ -z $open_prs ]] || skip "a release PR is already open against $branch: ${open_prs//$'\n'/, }"

breaking=$({
  grep -E '^[0-9a-f]+ [a-z]+(\([^)]*\))?!:' <<<"$commits" || true
  git log --first-parent -E --grep='^BREAKING[ -]CHANGE:' --format='%H %s' "${prev}..${head}"
} | awk '!seen[$1]++')
feats=$(grep -E '^[0-9a-f]+ feat(\([^)]*\))?:' <<<"$commits" || true)

if [[ -n $breaking ]]; then
  next="v$((prev_major + 1)).0.0"
  reason="breaking change since $prev"
  decision="$(list "$breaking")"
elif [[ -n $feats ]]; then
  next="v${prev_major}.$((prev_minor + 1)).0"
  reason="minor: $(grep -c . <<<"$feats") feat commit(s) since $prev"
  decision="$(list "$feats")"
else
  next="v${prev_major}.${prev_minor}.$((prev_patch + 1))"
  reason="patch: $count commit(s) since $prev, none of them feat or breaking"
  decision="$(list "$commits")"
fi

if git rev-parse -q --verify "refs/tags/${next}" >/dev/null; then
  die "tag $next already exists but is not reachable from $branch"
fi

output version "$next"
output reason "$reason"
echo "Commits that decided the version:"
echo "$decision"
echo

# Draft notes. generate-notes lists merged PRs as "* <title> by @<login> in <url>".
# Most PRs are unlabelled, so they are grouped by their conventional-commit prefix
# instead of .github/release.yml categories.
generated=$(gh api -X POST "repos/${repo}/releases/generate-notes" \
  -f tag_name="$next" -f target_commitish="$head" -f previous_tag_name="$prev" --jq '.body')

features="" fixes="" docs="" others="" deps=""
entry_re='^\* (.+) by @([^ ]+) in https://github\.com/[^/]+/[^/]+/pull/([0-9]+)$'
feat_re='^feat(\([^)]*\))?!?:'
fix_re='^fix(\([^)]*\))?!?:'
docs_re='^docs(\([^)]*\))?!?:'
while IFS= read -r line; do
  [[ $line =~ $entry_re ]] || continue
  title=${BASH_REMATCH[1]} login=${BASH_REMATCH[2]} number=${BASH_REMATCH[3]}
  case $title in
    release:* | "chore: prepare release"*) continue ;;
  esac
  if [[ $login == "dependabot[bot]" ]]; then
    deps+="${number}"$'\n'
  elif [[ $title =~ $feat_re ]]; then
    features+="- ${title} (#${number})"$'\n'
  elif [[ $title =~ $fix_re ]]; then
    fixes+="- ${title} (#${number})"$'\n'
  elif [[ $title =~ $docs_re ]]; then
    docs+="- ${title} (#${number})"$'\n'
  else
    others+="- ${title} (#${number})"$'\n'
  fi
done <<<"$generated"
if [[ -n $deps ]]; then
  deps=$(sort -n <<<"$deps" | grep . | sed 's/^/#/' | paste -sd, - | sed 's/,/, /g')
  others+="- Dependency updates from Dependabot (${deps})"$'\n'
fi

# Commits without "(#N)" have no PR, so generate-notes does not list them. Today
# these are the security fixes merged from advisory forks.
security=""
while read -r sha subject; do
  [[ -n $sha ]] || continue
  [[ $subject =~ \(#[0-9]+\)$ ]] && continue
  security+="- TODO: describe and link the advisory for $(short "$sha") (${subject})"$'\n'
done <<<"$commits"

section() {
  if [[ -n $2 ]]; then
    printf '## %s\n\n%s\n' "$1" "$2"
  fi
}

notes=$(
  printf '## Highlights\n\n<!-- Summarize the release in a sentence or two. -->\n\n'
  section "New Features" "$features"
  section "Bug Fixes" "$fixes"
  section "Security Fixes" "$security"
  section "Documentation" "$docs"
  section "Other Changes" "$others"
)

echo "Draft release notes:"
echo "$notes"

summary "## ${next} for ${branch}" "" "${reason}" "" "$decision" "" "<details><summary>Draft notes</summary>" "" "$notes" "" "</details>"

if [[ -n $breaking ]]; then
  issue_title="release: breaking change on $branch since $prev"
  if $dry_run; then
    echo "Dry run: would open the issue \"$issue_title\" instead of a release PR."
    exit 0
  fi
  existing=$(gh api -X GET search/issues \
    -f q="repo:${repo} is:issue is:open in:title \"${issue_title}\"" --jq '.total_count')
  if [[ $existing != 0 ]]; then
    echo "An issue titled \"$issue_title\" is already open."
    exit 0
  fi
  jq -n --arg title "$issue_title" --arg body "$(
    # shellcheck disable=SC2016 # the backticks are Markdown
    printf 'The monthly release run for `%s` found breaking changes since %s, so it did not open a release PR:\n\n%s\n\n' \
      "$branch" "$prev" "$decision"
    printf 'A major release needs a super majority of owners (see RELEASING.md). Either open the release PR by hand, or revert or reword the commits and let the next run open a minor or patch release.\n'
  )" '{title: $title, body: $body}' | gh api "repos/${repo}/issues" --input - --jq '.html_url'
  exit 0
fi

if $dry_run; then
  echo "Dry run: would open \"release: ORAS Go ${next}\" against $branch from chore/release-${next}."
  exit 0
fi

release_branch="chore/release-${next}"
headline="chore: prepare release ${next}"

# A run that failed after creating the branch leaves it behind. Reuse it only if
# it is exactly what this run would create; anything else needs a human.
ref_sha=$(gh api "repos/${repo}/git/matching-refs/heads/${release_branch}" \
  --jq ".[] | select(.ref == \"refs/heads/${release_branch}\") | .object.sha")
commit_sha=""
if [[ -z $ref_sha ]]; then
  jq -n --arg ref "refs/heads/${release_branch}" --arg sha "$head" '{ref: $ref, sha: $sha}' |
    gh api "repos/${repo}/git/refs" --input - >/dev/null
elif [[ $ref_sha != "$head" ]]; then
  tip_subject=$(gh api "repos/${repo}/commits/${ref_sha}" --jq '.commit.message | split("\n")[0]')
  tip_parents=$(gh api "repos/${repo}/commits/${ref_sha}" --jq '.parents | map(.sha) | join(" ")')
  if [[ $tip_parents == "$head" && $tip_subject == "$headline" ]]; then
    commit_sha=$ref_sha
  else
    die "branch $release_branch already exists at $ref_sha, which is not an empty release commit on $branch; delete it and re-run"
  fi
fi

# createCommitOnBranch signs the commit as the App, so it shows as Verified.
if [[ -z $commit_sha ]]; then
  commit_sha=$(jq -n \
    --arg query 'mutation($input: CreateCommitOnBranchInput!) { createCommitOnBranch(input: $input) { commit { oid } } }' \
    --arg repo "$repo" --arg branch "$release_branch" --arg head "$head" \
    --arg headline "$headline" --arg body "Signed-off-by: ${bot_name} <${bot_email}>" \
    '{query: $query, variables: {input: {
       branch: {repositoryNameWithOwner: $repo, branchName: $branch},
       message: {headline: $headline, body: $body},
       expectedHeadOid: $head,
       fileChanges: {}}}}' |
    gh api graphql --input - --jq '.data.createCommitOnBranch.commit.oid')
fi
echo "Release commit: $commit_sha on $release_branch"

pr=$(jq -n --arg title "release: ORAS Go ${next}" --arg head "$release_branch" --arg base "$branch" --arg body "$notes" \
  '{title: $title, head: $head, base: $base, body: $body}' |
  gh api "repos/${repo}/pulls" --input - --jq '[.number, .html_url] | join(" ")')
number=${pr%% *}
gh api "repos/${repo}/issues/${number}/labels" -f 'labels[]=release' >/dev/null

# The version decision goes in a comment, not the body: the body becomes the
# GitHub Release notes verbatim.
jq -n --arg body "$(
  printf 'Opened by the monthly release workflow. **%s**: %s.\n\n' "$next" "$reason"
  printf 'Commits that decided the version:\n\n%s\n\n' "$decision"
  printf 'Before approving, check the version (a pushed tag cannot be deleted), fill in Highlights, edit the draft notes into their final form, and replace any security-fix TODOs with advisory links. The PR body becomes the release notes verbatim.\n'
)" '{body: $body}' | gh api "repos/${repo}/issues/${number}/comments" --input - >/dev/null

output pr "$number"
echo "Opened ${pr#* }"
summary "" "Opened ${pr#* }"
