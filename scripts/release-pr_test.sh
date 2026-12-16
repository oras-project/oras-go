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

# Tests scripts/release-pr.sh against throwaway git repositories, with a fake
# gh on PATH that answers the API calls and logs them.
#
# Usage: scripts/release-pr_test.sh

set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/release-pr.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir "$work/bin"
cat >"$work/bin/gh" <<'FAKE'
#!/usr/bin/env bash
# Fake gh: prints what the real call would print after its --jq filter.
set -euo pipefail
{
  printf 'gh'
  printf ' %q' "$@"
  printf '\n'
} >>"$GH_LOG"
args=" $* "
if [[ $args == *" --input - "* ]]; then
  cat >>"$GH_LOG"
  echo >>"$GH_LOG"
fi
field() {
  local prev=""
  for a in "$@"; do
    if [[ $prev == -f && $a == "$FIELD="* ]]; then
      echo "${a#*=}"
    fi
    prev=$a
  done
}
case $args in
  *"/pulls?state=open"*) printf '%s' "${FAKE_OPEN_PRS:-}" ;;
  *"/releases/generate-notes"*)
    # Mimic generate-notes: one line per first-parent commit with a PR number.
    from=$(FIELD=previous_tag_name field "$@")
    to=$(FIELD=target_commitish field "$@")
    echo "## What's Changed"
    git log --first-parent --format='%an%x09%s' "${from}..${to}" |
      while IFS=$'\t' read -r author subject; do
        if [[ $subject =~ ^(.*)\ \(#([0-9]+)\)$ ]]; then
          echo "* ${BASH_REMATCH[1]} by @${author} in https://github.com/test/repo/pull/${BASH_REMATCH[2]}"
        fi
      done
    echo
    echo "**Full Changelog**: https://github.com/test/repo/compare/${from}...v9.9.9"
    ;;
  *" search/issues "*) echo "${FAKE_ISSUE_COUNT:-0}" ;;
  *"/issues --input"*) echo "https://github.com/test/repo/issues/7" ;;
  *"/git/matching-refs/"*) printf '%s' "${FAKE_REF_SHA:-}" ;;
  *"/commits/"*message*) echo "${FAKE_TIP_SUBJECT:-}" ;;
  *"/commits/"*parents*) echo "${FAKE_TIP_PARENTS:-}" ;;
  *" graphql "*) echo "1111111111111111111111111111111111111111" ;;
  *"/pulls --input"*) echo "42 https://github.com/test/repo/pull/42" ;;
  *) ;;
esac
FAKE
chmod +x "$work/bin/gh"
export PATH="$work/bin:$PATH"
export GITHUB_REPOSITORY=test/repo
unset GITHUB_OUTPUT GITHUB_STEP_SUMMARY FAKE_OPEN_PRS FAKE_ISSUE_COUNT FAKE_REF_SHA FAKE_TIP_SUBJECT FAKE_TIP_PARENTS

failures=0
current=""
fail() {
  echo "FAIL [$current]: $*" >&2
  failures=$((failures + 1))
}
assert_contains() {
  [[ $1 == *"$2"* ]] || fail "expected output to contain: $2"$'\n'"--- output ---"$'\n'"$1"
}
assert_not_contains() {
  [[ $1 != *"$2"* ]] || fail "expected output not to contain: $2"$'\n'"--- output ---"$'\n'"$1"
}

# new_repo <name> <module major>: a repo whose main has go.mod and a v<major>.0.0 tag.
new_repo() {
  current=$1
  repo_dir="$work/$1"
  export GH_LOG="$work/$1.log"
  : >"$GH_LOG"
  git init -q -b main "$repo_dir"
  cd "$repo_dir"
  git config user.name tester
  git config user.email tester@example.com
  git config commit.gpgsign false
  git config tag.gpgsign false
  echo "module github.com/test/repo/$2" >go.mod
  git add go.mod
  git commit -q -m "initial"
}
commit() {
  git commit -q --allow-empty -m "$1"
}
tag() {
  git tag -a "$1" -m "$1"
}
run() {
  local status=0
  out=$("$script" "$@" 2>&1) || status=$?
  if [[ $status -ne 0 ]]; then
    fail "exit status $status"$'\n'"$out"
  fi
}
run_fails() {
  if out=$("$script" "$@" 2>&1); then
    fail "expected a non-zero exit"$'\n'"$out"
  fi
}

# feat bumps the minor; notes are grouped by prefix.
new_repo feat v3
tag v3.0.0
commit "fix(remote): handle a thing (#11)"
commit "feat(config): add a knob (#12)"
commit "docs: explain the knob (#13)"
commit "ci: tweak a workflow (#14)"
run main --dry-run
assert_contains "$out" "version=v3.1.0"
assert_contains "$out" "reason=minor: 1 feat commit(s) since v3.0.0"
assert_contains "$out" "feat(config): add a knob (#12)"
assert_contains "$out" $'## New Features\n\n- feat(config): add a knob (#12)'
assert_contains "$out" $'## Bug Fixes\n\n- fix(remote): handle a thing (#11)'
assert_contains "$out" $'## Documentation\n\n- docs: explain the knob (#13)'
assert_contains "$out" $'## Other Changes\n\n- ci: tweak a workflow (#14)'
assert_contains "$out" "## Highlights"
assert_not_contains "$out" "## Security Fixes"
assert_not_contains "$(cat "$GH_LOG")" "graphql"

# Without feat commits it is a patch.
new_repo patch v3
tag v3.0.0
commit "fix: one (#21)"
commit "fix(oci): two (#22)"
run main --dry-run
assert_contains "$out" "version=v3.0.1"
assert_contains "$out" "reason=patch: 2 commit(s) since v3.0.0, none of them feat or breaking"

# A month of Dependabot bumps still gets a release, with the bumps on one line.
new_repo deps v3
tag v3.0.0
GIT_AUTHOR_NAME='dependabot[bot]' commit "build(deps): bump a (#31)"
GIT_AUTHOR_NAME='dependabot[bot]' commit "build(deps): bump b (#32)"
run main --dry-run
assert_contains "$out" "version=v3.0.1"
assert_contains "$out" "- Dependency updates from Dependabot (#31, #32)"
assert_not_contains "$out" "- build(deps)"

# Nothing but the bot's own release commit: skip.
new_repo nochanges v3
tag v3.0.0
commit "chore: prepare release v3.0.1 (#41)"
run main --dry-run
assert_contains "$out" "skip=true"
assert_contains "$out" "reason=no commits on main since v3.0.0"
assert_not_contains "$out" "version="

# An open release PR against the branch: skip.
new_repo openpr v3
tag v3.0.0
commit "fix: one (#51)"
FAKE_OPEN_PRS="#99 release: ORAS Go v3.0.1" run main --dry-run
assert_contains "$out" "skip=true"
assert_contains "$out" "a release PR is already open against main: #99 release: ORAS Go v3.0.1"

# A "!" subject or BREAKING CHANGE footer means an issue, not a PR.
new_repo bang v3
tag v3.0.0
commit "feat(remote)!: drop an option (#61)"
run main --dry-run
assert_contains "$out" "version=v4.0.0"
assert_contains "$out" "reason=breaking change since v3.0.0"
assert_contains "$out" "would open the issue"
run main
log=$(cat "$GH_LOG")
assert_contains "$log" "search/issues"
assert_contains "$log" '"title": "release: breaking change on main since v3.0.0"'
assert_not_contains "$log" "graphql"
assert_not_contains "$log" "git/refs"

new_repo footer v3
tag v3.0.0
git commit -q --allow-empty -m "fix: change a default (#62)" -m "BREAKING CHANGE: the default is now off"
run main --dry-run
assert_contains "$out" "reason=breaking change since v3.0.0"
FAKE_ISSUE_COUNT=1 run main
assert_contains "$out" "is already open"
assert_not_contains "$(cat "$GH_LOG")" "/issues --input"

# A security fix merged from an advisory fork is a merge commit without a PR.
new_repo fork v3
tag v3.0.0
git switch -q -c advisory
commit "fix: the vulnerability"
git switch -q main
commit "fix: unrelated (#71)"
git merge -q --no-ff -m "Merge commit from fork" advisory
run main --dry-run
assert_contains "$out" "version=v3.0.1"
assert_contains "$out" "## Security Fixes"
assert_contains "$out" "(Merge commit from fork)"
assert_not_contains "$out" "the vulnerability"
assert_contains "$out" $'## Bug Fixes\n\n- fix: unrelated (#71)'

# A security fix alone still counts as a patch.
new_repo forkonly v3
tag v3.0.0
git switch -q -c advisory
commit "feat: not a release-history commit"
git switch -q main
git merge -q --no-ff -m "Merge commit from fork" advisory
run main --dry-run
assert_contains "$out" "version=v3.0.1"

# A v2 tag reachable from main must not be used as main's base.
new_repo v2onmain v3
tag v3.0.0
git switch -q -c side
commit "fix: on a side branch"
tag v2.7.1
git switch -q main
commit "feat: on main (#81)"
git merge -q --no-ff -m "Merge side (#82)" side
run main --dry-run
assert_contains "$out" "version=v3.1.0"

# A maintenance branch reads its major from its own go.mod, via origin/<branch>.
new_repo maint v3
tag v3.0.0
git switch -q -c v2 HEAD~0
echo "module oras.land/oras-go/v2" >go.mod
git commit -q -am "v2 module"
tag v2.7.0
commit "fix: backport (#91)"
git update-ref refs/remotes/origin/v2 HEAD
git switch -q main
git branch -q -D v2
run v2 --dry-run
assert_contains "$out" "version=v2.7.1"
assert_contains "$out" $'## Bug Fixes\n\n- fix: backport (#91)'

# A full run creates the branch at the head, commits, opens and labels the PR.
new_repo full v3
tag v3.0.0
commit "feat: a feature (#101)"
head=$(git rev-parse HEAD)
outputs="$work/full.outputs"
GITHUB_OUTPUT=$outputs run main
log=$(cat "$GH_LOG")
assert_contains "$log" "\"ref\": \"refs/heads/chore/release-v3.1.0\""
assert_contains "$log" "\"sha\": \"$head\""
assert_contains "$log" "\"expectedHeadOid\": \"$head\""
assert_contains "$log" '"headline": "chore: prepare release v3.1.0"'
assert_contains "$log" 'Signed-off-by: oras-project-release-bot[bot] <362079208+oras-project-release-bot[bot]@users.noreply.github.com>'
assert_contains "$log" '"title": "release: ORAS Go v3.1.0"'
assert_contains "$log" '"base": "main"'
assert_contains "$log" "repos/test/repo/issues/42/labels -f labels\\[\\]=release"
assert_contains "$log" "repos/test/repo/issues/42/comments"
assert_contains "$(cat "$outputs")" "pr=42"
assert_contains "$(cat "$outputs")" "version=v3.1.0"

# A leftover branch at the head (commit step failed): commit on it.
new_repo leftover v3
tag v3.0.0
commit "fix: one (#111)"
head=$(git rev-parse HEAD)
FAKE_REF_SHA=$head run main
log=$(cat "$GH_LOG")
assert_not_contains "$log" "repos/test/repo/git/refs --input"
assert_contains "$log" "graphql"

# A leftover release commit (PR step failed): reuse it.
new_repo reuse v3
tag v3.0.0
commit "fix: one (#121)"
head=$(git rev-parse HEAD)
FAKE_REF_SHA=abc FAKE_TIP_SUBJECT="chore: prepare release v3.0.1" FAKE_TIP_PARENTS=$head run main
log=$(cat "$GH_LOG")
assert_not_contains "$log" "graphql"
assert_contains "$log" '"title": "release: ORAS Go v3.0.1"'

# Anything else on that branch fails the run.
new_repo stale v3
tag v3.0.0
commit "fix: one (#131)"
FAKE_REF_SHA=abc FAKE_TIP_SUBJECT="something else" FAKE_TIP_PARENTS=def run_fails main
assert_contains "$out" "already exists at abc"
assert_not_contains "$(cat "$GH_LOG")" "/pulls --input"

# Bad arguments and missing tags.
new_repo args v3
run_fails
run_fails feature/x --dry-run
assert_contains "$out" "unsupported branch"
run_fails main --dry-run
assert_contains "$out" "no stable v3.x tag"

if [[ $failures -gt 0 ]]; then
  echo "$failures assertion(s) failed" >&2
  exit 1
fi
echo "release-pr.sh: all tests passed"
