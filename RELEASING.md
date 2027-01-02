# Releasing oras-go

Releases are created via a GitOps workflow. A release pull request is opened
automatically on the 1st of each month at 14:00 UTC, and merging a pull
request with the `release` label into `main` or `v2` (`v2` has its own
`release.yml`) automatically tags the commit and publishes the GitHub Release.
The pull request title supplies the version to tag.

## Monthly release PRs

On the 1st of each month at 14:00 UTC, the
[release-pr workflow](.github/workflows/release-pr.yml) opens the release PR
for `main` (v3) and for `v2`. Owners then edit the notes, follow
[Approve and merge](#approve-and-merge), and merge.

For each branch, [`scripts/release-pr.sh`](scripts/release-pr.sh):

- **Skips** the branch if it has no commits since its latest stable tag
  (ignoring `chore: prepare release` commits), or if a `release:` PR is
  already open against it. A month with only dependency updates still gets a
  release.
- **Picks the version** from the latest stable tag of the branch's major
  version: a minor bump if any commit since is `feat:` or `feat(...):`,
  otherwise a patch bump. Security fixes merged from advisory forks count as a
  patch.
- **Opens an issue instead** if any commit is a breaking change (`!:` or a
  `BREAKING CHANGE:` footer), because a major release is the owners' decision.
- **Opens the PR** from `chore/release-vX.Y.Z` with an empty, Verified commit
  by `oras-project-release-bot[bot]`, titled `release: ORAS Go vX.Y.Z` and labelled
  `release`. The body is draft notes grouped by conventional-commit prefix,
  with Dependabot updates on one line. A comment on the PR lists the commits
  that decided the version.

Before approving a bot-opened release PR:

- Check the version. A pushed tag cannot be deleted.
- Fill in Highlights and edit the notes into their final form.
- Replace each `TODO` under Security Fixes with the advisory description and
  link. Those commits have no PR, so the draft cannot describe them.

The bot is not an owner, so a bot-opened PR needs the full number of owner
approvals listed in [Get approvals](#get-approvals), from any owners.

To open a release PR outside the schedule, or to preview one, run the workflow
by hand (Actions → release-pr → Run workflow) and pick the branch.
`dry_run` is on by default and only prints the version and notes. The same
preview works locally from a clone with full history and an `upstream` remote:

```bash
GITHUB_REPOSITORY=oras-project/oras-go RELEASE_PR_REMOTE=upstream \
  scripts/release-pr.sh v2 --dry-run
```

The notes come from the `generate-notes` API, which needs a token with write
access to the repository. Run `scripts/release-pr_test.sh` after changing the
script.

If the workflow fails, follow [Manual release (fallback)](#manual-release-fallback)
below. A `chore/release-vX.Y.Z` branch left by a failed run is reused when it
holds only the empty release commit. Otherwise the run fails until the branch
is deleted.

## Approve and merge

These steps apply to every release PR, whether opened by the monthly workflow
or manually.

### Get approvals

The number of approvals required from the owners listed in
[OWNERS.md](OWNERS.md) depends on the kind of release. The author counts
toward the total, so an owner-authored release PR needs one fewer review than
the number below, and no release can be approved by its author alone:

| Release type | Owner approvals (author included) |
| --- | --- |
| Patch (`vX.Y.Z` → `vX.Y.Z+1`) | 2 owners |
| Minor (`vX.Y.Z` → `vX.Y+1.0`) | 2 owners |
| Major (`vX.Y.Z` → `vX+1.0.0`) | super majority of owners (more than two thirds) |

These tiers are project policy, not an enforced gate: GitHub branch protection
supports only a single fixed approval count, so it cannot express
per-release-type requirements.

Reviewers should verify:

- The target commit is correct
- The release notes are accurate and complete
- All CI checks pass

### Merge

Merge the PR. The [release workflow](.github/workflows/release.yml)
automatically:

1. Finds the release PR that was merged as the pushed commit and extracts the
   version from its title (`release: ORAS Go v3.0.0` → `v3.0.0`)
2. Creates and pushes the annotated git tag as `oras-project-release-bot[bot]`
3. Publishes the GitHub Release with the PR body as release notes

#### How the tag is pushed

Tags are protected by an org ruleset that `GITHUB_TOKEN` cannot bypass. The
`tag` job therefore mints a short-lived token from the org-owned GitHub App
`oras-project-release-bot`, which is a bypass actor on the tag-create ruleset
only. The App client ID (`RELEASE_APP_CLIENT_ID` variable) and private key (`RELEASE_APP_KEY`
secret) live in the `release` Environment, which only `main` and `v2` can
deploy to, so no other workflow or branch can read the key. The App token is
never present in the job that runs GoReleaser.

## Manual release (fallback)

Use these steps for off-cycle releases or when the monthly workflow fails. They
also apply to `v2`, with `v2` in place of `main`.

### 1. Create a release branch

The release branch needs at least one commit so GitHub will allow a PR to be
opened. It must live in `oras-project/oras-go`: the release workflow ignores
pull requests from forks, so merging a fork branch will not publish a release.

Use an empty commit as a lightweight marker. The branch may follow the usual
repository naming conventions because its name does not control the release:

```bash
git fetch upstream
git checkout -b chore/release-v3.0.0 upstream/main
git commit --allow-empty -s -m "chore: prepare release v3.0.0"
git push upstream chore/release-v3.0.0
```

The release does not need to contain the changes being released — those are
already on `main`. The PR is a trigger: when it merges, the workflow tags the
PR's `merge_commit_sha` (the exact commit that landed on `main`), which includes
all prior work on the branch.

### 2. Open a pull request

Open a PR titled `release: ORAS Go v3.0.0` targeting the `main` branch and add the
`release` label **before merging** - the release workflow runs on the push to
`main` and looks up the merged PR's labels at that moment.

If a release PR was merged without the label, add the label and re-run the
`release` workflow run for its merge commit.

Write the release notes directly in the PR description using the format that
[`scripts/release-pr.sh`](scripts/release-pr.sh) generates (with Dependabot
updates grouped on one line under `Other Changes`):

```markdown
## Highlights
...

## New Features
...

## Bug Fixes
...

## Security Fixes
...

## Documentation
...

## Other Changes
- Dependency updates from Dependabot (#...)
...
```

The PR description becomes the GitHub Release body verbatim, so write it in
its final form. Once the PR is open, follow [Approve and merge](#approve-and-merge)
above.

## Pre-releases

Tags containing `-alpha`, `-beta`, or `-rc` (e.g., `v3.0.0-rc.1`) are
automatically marked as pre-release on GitHub. Use the corresponding PR title,
for example `release: ORAS Go v3.0.0-rc.1`.

## Testing the workflow locally

Four levels of local validation are available without triggering a real release:

**1. Validate the GoReleaser config:**
```bash
goreleaser check
```

**2. Validate workflow structure and job matching (dry run):**
```bash
act push \
  -e .github/act/push-event.json \
  -W .github/workflows/release.yml \
  -n
```

**3. Run the PR lookup against a real past release (Colima + cached actions required):**
```bash
act push \
  -e .github/act/push-event.json \
  -W .github/workflows/release.yml \
  -j find-pr \
  -s GITHUB_TOKEN="$(gh auth token)" \
  --pull=false \
  --action-offline-mode \
  --container-daemon-socket -
```

The fixture at `.github/act/push-event.json` points at the merge commit of the
v3.0.0 release PR, so the `find-pr` job prints `version=v3.0.0` and `pr=1710`.
Only `find-pr` is run: the `tag` job needs the App key from the `release`
Environment and would push a real tag, so it is not run locally.

**4. Validate the release-pr workflow for a schedule or a dispatch (dry run):**
```bash
act schedule -e .github/act/release-pr-schedule.json -W .github/workflows/release-pr.yml -n
act workflow_dispatch -e .github/act/release-pr-dispatch.json -W .github/workflows/release-pr.yml -n
```

The schedule fixture expands the matrix to `main` and `v2`; the dispatch
fixture runs only `v2` with `dry_run` set.

The job is skipped in forks, and `act` takes the repository from the `origin`
remote. If `origin` is your fork, add `--remote-name upstream`, where `upstream`
is the remote for oras-project/oras-go.

## Updating the documentation site

After a release, update [oras-www](https://github.com/oras-project/oras-www)
to reflect the new version:

- Update the Go client library version status and links in
  `versioned_docs/version-<latest>/client_libraries/go.mdx` (currently
  [`versioned_docs/version-1.4/client_libraries/go.mdx`](https://github.com/oras-project/oras-www/blob/main/versioned_docs/version-1.4/client_libraries/go.mdx)).
- For a new major or minor release, add a release post under `blog/` (see
  existing posts in
  [`blog/`](https://github.com/oras-project/oras-www/tree/main/blog)).
- Follow the local preview and build instructions in
  [`README.md`](https://github.com/oras-project/oras-www/blob/main/README.md)
  when testing changes.
