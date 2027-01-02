# GitHub Flow

Use an ordinary PR for delivery, mainline fixes, adhoc work and Upgrade.
For release work, see [Exceptions](#exceptions).
Never rebase. Never use a fast-forward-only merge between differently named Branches.
These rules apply even if local defaults or a request conflict with them.

| Variable | Value |
| --- | --- |
| `REPO`, `PR` | Target GitHub repository (`owner/name`) and PR number |
| `REMOTE`, `TARGET` | Verified Git remote and Target Branch name |
| `BRANCH`, `WT` | Temporary source Branch name and absolute Worktree path |
| `TARGET_WT` | Absolute path of the Worktree that has the local Target checked out |
| `T`, `H` | Latest verified remote Target tip and verified final PR Head |
| `TITLE`, `BODY_FILE` | PR title and path to the PR body |
| `PATHS_FILE`, `MSG_FILE` | Path list and Commit message files outside the Worktree |
| `OLD`, `BASE`, `NEW` | Original local tip, last Commit to preserve and new local tip |
| `VERIFIED` | Remote source tip from a fresh query |

Use full Commit SHAs. Run each block separately. On error, stop that operation.
Keep the evidence and report the cause, impact and remaining work.
Verify write authorization and actual permission before each write.

## Identify the work

At startup or handoff, match the repository, fetch and push URLs, Target, source repository, Branch and Worktree.
Check existing PRs across Targets. Verify the source owner even when names match.
If the source is a fork, verify its remote and use an owner-qualified Head for creation.
Use the write examples below for a same-repository PR.

```sh
# cmd: identity
(
  git remote -v &&
  git worktree list --porcelain
)
```

```sh
# cmd: find-pr
gh pr list -R "$REPO" --head "$BRANCH" --state all --limit 100 \
  --json number,url,state,isDraft,baseRefName,headRefName,headRefOid,isCrossRepository,headRepositoryOwner
```

If results reach the limit, increase it before concluding that no matching PR exists.
Resume existing work only after you confirm ownership.
Protect unrelated edits, including edits in the main Worktree.
Never force a switch, reset user work or clear someone else's index.

Fetch only the Target. Use the returned SHA as `T`. Never rely on a cached ref after a failure.

```sh
# cmd: target
(
  git fetch --no-tags "$REMOTE" "refs/heads/${TARGET}:refs/remotes/${REMOTE}/${TARGET}" &&
  git rev-parse --verify "refs/remotes/${REMOTE}/${TARGET}^{commit}"
)
```

For new work, choose an unused temporary Branch and a separate Worktree.
An unrelated dirty main Worktree does not block this step.

```sh
# cmd: isolate
git worktree add --no-track -b "$BRANCH" "$WT" "$T"
```

To resume an open PR, use `source-tip` below. Match the exact remote tip `VERIFIED` to the PR's `headRefOid`.
If the object is missing, use `fetch-head` below. Verify the match again.
If the local Branch does not exist, create it in a separate Worktree.

```sh
# cmd: resume
(
  test -n "$VERIFIED" && test "$BRANCH" != "$TARGET" &&
  test "$(git rev-parse --verify --end-of-options "${VERIFIED}^{commit}")" = "$VERIFIED" &&
  git worktree add --no-track -b "$BRANCH" "$WT" "$VERIFIED"
)
```

For an existing Branch, use its own Worktree. If necessary, check it out in an unused separate Worktree.
Inspect local changes and unpublished Commits first.
Only to fast-forward the same Branch, use this block in its clean, idle Worktree.
If the histories diverge, preserve both and report the difference.

```sh
# cmd: catch-up
(
  export GIT_NO_REPLACE_OBJECTS=1
  test -n "$BRANCH" &&
  test "$(git branch --show-current)" = "$BRANCH" && test "$BRANCH" != "$TARGET" &&
  test -n "$VERIFIED" && test "$(git rev-parse --verify --end-of-options "${VERIFIED}^{commit}")" = "$VERIFIED" &&
  changes=$(git status --porcelain --untracked-files=all --ignore-submodules=none) &&
  test -z "$changes" &&
  git merge-base --is-ancestor HEAD "$VERIFIED" || exit 1
  for marker in MERGE_HEAD CHERRY_PICK_HEAD REVERT_HEAD rebase-merge rebase-apply BISECT_LOG sequencer; do
    file=$(git rev-parse --git-path "$marker") && test ! -e "$file" || exit 1
  done
  git merge --ff-only --no-autostash --no-overwrite-ignore "$VERIFIED"
)
```

## Commit and open a Draft

Run the next commands at the root of the selected Worktree.
Inspect the index first. If it contains another task's changes, leave them intact. Isolate your work.

```sh
# cmd: index
git diff --cached --no-renames --name-only
```

List only this task's exact file paths in `PATHS_FILE`, with a NUL after each path.
Include both paths of each rename. For a deleted directory, include all its deleted files or the entire removed directory.
Check the full list before staging. If a staged deletion still exists on disk, clarify the intended change first.
Check all edits in those files. Never use an empty Commit as a placeholder.

```sh
# cmd: commit
(
  test -n "$BRANCH" && test "$(git branch --show-current)" = "$BRANCH" &&
  test -s "$PATHS_FILE" &&
  add_list=$(mktemp) || exit 1
  trap 'rm -f "$add_list"' EXIT
  xargs -0 printf "%s\0" <"$PATHS_FILE" | cmp -s - "$PATHS_FILE" ||
    { echo "Invalid NUL-separated path list." >&2; exit 1; }
  xargs -0 sh -c '
    for p do
      test -n "$p" || { echo "Empty path." >&2; exit 1; }
      if test -d "$p" && test ! -L "$p" &&
         ! git rev-parse -q --verify ":${p#./}" >/dev/null; then
        echo "List individual files in this directory: $p" >&2; exit 1
      fi
      indexed=$(git --literal-pathspecs ls-files -- "$p") || exit 1
      if test -z "$indexed"; then
        original=$(git --literal-pathspecs ls-tree --name-only HEAD -- "$p") || exit 1
        if test ! -e "$p" && test ! -L "$p"; then
          test -n "$original" || { echo "Unknown path: $p" >&2; exit 1; }
          continue
        fi
        test -z "$original" ||
          { echo "Staged deletion still present on disk: $p" >&2; exit 1; }
      fi
      printf "%s\0" "$p" || exit 1
    done
  ' sh <"$PATHS_FILE" >"$add_list" &&
  { test ! -s "$add_list" ||
    git --literal-pathspecs add --pathspec-from-file="$add_list" --pathspec-file-nul; } &&
  git --literal-pathspecs commit -F "$MSG_FILE" --pathspec-from-file="$PATHS_FILE" --pathspec-file-nul
)
```

If authorization covers local work only, stop here. Report the missing permission to push and open a PR.
With remote write authorization, push the first substantive Commit. Open the Draft immediately.
Do not wait for implementation, Review or smoke to finish.

```sh
# cmd: push
(
  test "$(git branch --show-current)" = "$BRANCH" &&
  git push "$REMOTE" "HEAD:refs/heads/${BRANCH}"
)
```

An Issue can have several PRs. Check each source and Target separately.
For partial delivery, use ordinary references only. Avoid closing keywords and automatic closure links.

```sh
# cmd: draft
gh pr create -R "$REPO" --draft --base "$TARGET" --head "$BRANCH" --title "$TITLE" --body-file "$BODY_FILE"
```

If creation fails or the result is unclear, repeat `find-pr` first.
Resume the matching PR. Investigate a different Target or a closed PR before proceeding.
Only after you confirm absence, retry creation once.
If the query or retry fails, report the actual remote state and remaining work.
Do not repeat the Commit or open a non-Draft PR.
The calling Intent maintains the PR body and one Delivery Context Comment per PR.

## Integrate Target changes

If the Target advances, refresh `T`. Assess project conditions and impact, including new callers.
Advance alone does not require integration or a full rerun.
If integration is necessary, use the clean temporary Branch. Preserve both histories.
Resolve conflicts within scope. Check the resulting content and reassess Review and tests.

```sh
# cmd: integrate
(
  test "$(git branch --show-current)" = "$BRANCH" &&
  git merge --no-ff --no-autostash --no-overwrite-ignore --no-edit "$T"
)
```

If `integrate` stops for conflicts, verify that this merge belongs to the task.
List only the exact resolved paths in a nonempty `PATHS_FILE`. End each path with NUL.
Include resolutions already staged, even deletions.
Check each listed path for unrelated edits. This block updates tracked paths only.
It checks the entire list before staging. It skips verified deletions already in the index.
If a listed path has `skip-worktree` or `assume-unchanged`, stop. Preserve the flags and investigate.
Check the message in `MSG_FILE` for unintended Issue closure.
Inspect all staged changes, including automatic resolutions. This block commits the **entire index**.
If unrelated work is present or the resolution exceeds scope, stop and report the blocker.

```sh
# cmd: conclude
(
  test -n "$BRANCH" &&
  test "$(git branch --show-current)" = "$BRANCH" &&
  test -n "$T" && test "$(git rev-parse --verify MERGE_HEAD)" = "$T" &&
  test -s "$PATHS_FILE" &&
  stage_list=$(mktemp) || exit 1
  trap 'rm -f "$stage_list"' EXIT
  # Some xargs implementations drop empty paths.
  xargs -0 printf "%s\0" <"$PATHS_FILE" | cmp -s - "$PATHS_FILE" &&
  xargs -0 sh -c '
    for path do
      path=${path#./}
      flags=$(git --literal-pathspecs ls-files -v -- "$path") || exit 1
      case "$flags" in
        "H "*|"M "*)
          for stage in 0 1 2 3; do
            git rev-parse -q --verify ":$stage:$path" >/dev/null && break
          done || exit 1
          printf "%s\0" "$path" || exit 1 ;;
        "")
          test ! -e "$path" && test ! -L "$path" &&
          { test "$(git cat-file -t "HEAD:$path" 2>/dev/null)" = blob ||
            test "$(git cat-file -t "MERGE_HEAD:$path" 2>/dev/null)" = blob; } || exit 1 ;;
        *) exit 1 ;;
      esac
    done
  ' sh <"$PATHS_FILE" >"$stage_list" &&
  { test ! -s "$stage_list" ||
    git --literal-pathspecs add -u --pathspec-from-file="$stage_list" --pathspec-file-nul; } &&
  unmerged=$(git diff --name-only --diff-filter=U) && test -z "$unmerged" &&
  git commit -F "$MSG_FILE"
)
```

## Squash once before the first Ready

Check the [PR timeline](pr-observe.md), Delivery Context and actual Git history together.
Look for Ready, conversion to Draft, forced updates and the previous Squash result.
A Draft flag alone proves none of these facts.

- If the PR was ever Ready or the Squash already succeeded, append fixes only.
- If the evidence is unclear, obtain the missing facts before any rewrite.
- Otherwise, identify the eligible range. Set `OLD` to the current local tip.

```sh
# cmd: candidates
git log --first-parent --format='%H %P %an <%ae> %s' "${T}..${OLD}" --
```

Use the unique [merge base](git-scope.md) with `T` as the earliest boundary.
On the first-parent line, preserve the latest boundary, Merge Commit or Commit that belongs to others or shared history.
Set `BASE` to that last preserved Commit. Preserve all its ancestors.
Keep released and shared Commits intact. Author names alone cannot establish ownership.
If fewer than two eligible ordinary Commits remain after `BASE`, skip Squash. Continue toward Ready.

For two or more eligible Commits, compare the trees before planning a rewrite.
If the trees match, inspect the full messages and the changes in the range.
A Revert can cancel a change but leave an unintended Issue closure in history.

```sh
# cmd: squash-range
(
  base_tree=$(git rev-parse --verify "${BASE}^{tree}") &&
  old_tree=$(git rev-parse --verify "${OLD}^{tree}") || exit 1
  if test "$base_tree" = "$old_tree"; then
    echo "Same tree"
    git log --format='%H %B' "${BASE}..${OLD}" --
  else
    echo "Different trees"
  fi
)
```

- If the trees differ, follow the rewrite procedure below.
- If the trees match, check for [unintended closure](delivery-context.md#prevent-unintended-issue-closure) and other history that must be removed.
  If you cannot rule out a risk, keep the Draft. Report the blocker to the Owner. Do not rewrite history.
  If the range is safe to keep, skip Squash. Record the reason in the Delivery Context.
  Continue all other Ready checks, including closure checks for the entire PR.

### Verify the remote before the local rewrite

```sh
# cmd: source-tip
git ls-remote --exit-code "$REMOTE" "refs/heads/${BRANCH}"
```

Use the SHA of the exact ref as `VERIFIED`. Expect one row.
If the Branch is missing (exit 2) or the query fails, stop and investigate.
Identify any collaborator's work before proceeding. Check that `VERIFIED` equals or precedes `OLD`.

```sh
# cmd: source-in-history
git merge-base --is-ancestor "$VERIFIED" "$OLD"
```

```sh
# cmd: source-preserved
git merge-base --is-ancestor "$VERIFIED" "$BASE"
```

If `source-preserved` returns 0, only unpublished Commits will change. Use ordinary `push` after Squash.
If it returns 1, verify complete history. For other errors, stop.
Before rewriting any pushed Commit, confirm all of the following.

1. This task exclusively owns this ordinary temporary PR Branch. A visible tip does not prove exclusive use.
2. This is the only Squash before the first Ready.
3. Project policy permits the rewrite.
4. Explicit project or Owner authorization covers this rewrite. Reuse applicable authorization. `--yolo` grants no force-push rights.
5. The writer has actual permission.
6. You verified ownership of the affected content.

Never use this exception on mainline, `support`, Release or shared Branches.
If a condition is missing, keep the Draft and explain the gap.
For missing authorization alone, ask the project authority or Owner.
For a policy or permission block, ask the Owner to coordinate a remedy.
Recheck after resolution. Never bypass a required Squash or change policy.

### Preserve the tree

Use a clean, idle Worktree. Check the proposed message for unintended Issue closure.
Keep `OLD` for recovery. Check the result of project hooks and signing.
If the Commit fails, the block attempts to restore the original tip.
If recovery or the tree check fails, preserve the state for investigation. Do not push.

```sh
# cmd: squash
(
  test "$(git branch --show-current)" = "$BRANCH" &&
  test "$BRANCH" != "$TARGET" &&
  test "$(git rev-parse --verify HEAD)" = "$OLD" &&
  changes=$(git status --porcelain --untracked-files=all --ignore-submodules=none) &&
  test -z "$changes" &&
  git merge-base --is-ancestor "$BASE" "$OLD" &&
  count=$(git rev-list --count "${BASE}..${OLD}") &&
  test "$count" -ge 2 &&
  merges=$(git rev-list --merges "${BASE}..${OLD}") &&
  test -z "$merges" &&
  own=$(git rev-list --count "$OLD" "^$BASE" "^$T") &&
  test "$own" = "$count" &&
  git reset --soft "$BASE" || exit 1
  git commit -F "$MSG_FILE" || { git reset --soft "$OLD"; exit 1; }
  git diff --quiet --no-ext-diff --no-textconv --ignore-submodules=none "$OLD" HEAD -- &&
  git rev-parse --verify HEAD
)
```

Set `NEW` to the resulting SHA. For an authorized rewrite of pushed history only, use this exact lease.
Never substitute a tracking ref, an implicit lease, `--force` or a `+` refspec.

```sh
# cmd: push-lease
(
  test -n "$VERIFIED" && test -n "$NEW" &&
  test "$(git branch --show-current)" = "$BRANCH" && test "$BRANCH" != "$TARGET" &&
  test "$(git rev-parse --verify --end-of-options "${VERIFIED}^{commit}")" = "$VERIFIED" &&
  test "$(git rev-parse --verify --end-of-options "${NEW}^{commit}")" = "$NEW" &&
  test "$(git rev-parse --verify HEAD)" = "$NEW" &&
  git push --force-with-lease="refs/heads/${BRANCH}:${VERIFIED}" "$REMOTE" "${NEW}:refs/heads/${BRANCH}"
)
```

If the push result is unclear, query `source-tip`. A match with `NEW` confirms the update.
If the tip differs, investigate before any further write.
On concurrent change or lease rejection, stop writes. Preserve both histories.
Report `OLD` and local `NEW`. Investigate the difference. Never refresh the lease to retry blindly.
Only if recovery is necessary and safe, restore the original local history in the idle Worktree.

```sh
# cmd: restore
(
  test "$(git branch --show-current)" = "$BRANCH" &&
  test "$(git rev-parse --verify HEAD)" = "$NEW" &&
  git diff --quiet --no-ext-diff --no-textconv --ignore-submodules=none "$OLD" "$NEW" -- &&
  git reset --soft "$OLD"
)
```

## Ready and merge

Before each Ready, have the caller confirm required Review and at least local smoke PASS for affected Modules.
Use the applicable repository entry when a Module has no separate entry.
Disclose an actual Capability placeholder. It permits continuation but never counts as PASS.
After Squash or fixes, reuse only applicable evidence. Repeat Review and tests for affected work and gaps.

1. Verify the repository, source, Target and original PR again. Push all required changes and dependencies.
2. Match the actual remote PR Head to the reviewed and verified candidate.
3. [Check Issue closure](pr-observe.md#check-issue-closure) before the first Ready and every later Ready.
   Correct unintended closure safely within permission. Otherwise keep the Draft and report to the Owner, even under external management.
4. Require authorization for Ready and subsequent actions. `--yolo` permits progression when all conditions hold.

```sh
# cmd: ready
gh pr ready "$PR" -R "$REPO"
```

If Ready fails or times out, check the timeline, Delivery Context and history again.
Complete only missing actions. Never repeat Squash.
After Ready, append fixes only, even after conversion to Draft.
Before pushing fixes, confirm the original PR remains open. Check its actual Head after the push.
If unintended closure becomes possible, warn the Owner immediately. External managers can merge at any time.
Correct the risk within permission. Do not initiate a merge.

Check the project configuration setting `merge_managed_externally`.

| Value | Action |
| --- | --- |
| Absent or `true` (default) | IG, GitHub or a person merges. MDF follows progress only, even with `--yolo`. |
| `false` | MDF initiates the merge only with authorization, permission and all project conditions met. Wait for required CI. |
| Invalid or unreadable | Report the problem. Do not merge. |

In both modes, preserve the final Head as an ancestor. Reject platform Squash Merge and Rebase Merge.
If the project permits only incompatible methods, stop and inform the Owner. Never change settings to proceed.

```sh
# cmd: merge-options
gh repo view "$REPO" --json mergeCommitAllowed,squashMergeAllowed,rebaseMergeAllowed,viewerPermission
```

```sh
# cmd: rules
gh api "repos/${REPO}/rules/branches/${TARGET}"
```

Check for `required_linear_history` and `merge_queue`. Confirm that the queue preserves ancestry before use.
Inability to read rules alone does not block progress. Report any uncertainty.
Recheck the Head and Target before merging. If either identity changes, reassess the facts, authorization and candidate.
Protect collaborator and bot Commits. Never merge or clean up against a misdirected Target.

For MDF-managed merges only, set `H` to the verified PR Head.
Do not add admin bypass, automatic merge or Branch deletion options.

```sh
# cmd: merge
gh pr merge "$PR" -R "$REPO" --merge --match-head-commit "$H"
```

For defects found after merge, start a separate authorized fix or inform the Owner.
Never append to the merged Branch or reopen the original PR.

## Verify inclusion

Read the [original PR](pr-observe.md). Match the repository, PR number, source repository and Branch, and expected Target.
Use the full final `headRefOid` as `H`. Cross-check the available source, expected candidate, timeline and handoff.
After automatic source deletion, consistent original PR records and Git history suffice. No local receipt is necessary.
Never infer `H` from a reused Branch, a cache or the Merge Commit.
Later work cannot replace `H` or qualify for cleanup with this PR.
If evidence conflicts without explanation or cannot establish `H`, report uncertainty. Preserve all resources.

Fetch a fresh `T` from the verified remote. Only a parent path from `T` to `H` proves inclusion.
Equality counts. A matching tree, Cherry-pick or platform state alone cannot prove inclusion.

```sh
# cmd: inclusion
(
  git fetch --no-tags "$REMOTE" "refs/heads/${TARGET}:refs/remotes/${REMOTE}/${TARGET}" &&
  T=$(git rev-parse --verify "refs/remotes/${REMOTE}/${TARGET}^{commit}") &&
  test -n "$H" && test "$(git rev-parse --verify --end-of-options "${H}^{commit}")" = "$H" ||
    { echo unknown; exit 0; }
  printf 'T=%s\n' "$T" >&2
  git --no-replace-objects merge-base --is-ancestor "$H" "$T"
  case "$?" in
    0) echo reachable ;;
    1) if test "$(git rev-parse --is-shallow-repository)" = false; then
         echo unreachable
       else
         echo unknown
       fi ;;
    *) echo unknown ;;
  esac
)
```

For shallow history, obtain the missing Target history when possible.
For a missing Head object, fetch the original PR ref. Do not change `H`.
After recovery, run `inclusion` again.

```sh
# cmd: deepen
git fetch --no-tags --unshallow "$REMOTE" "refs/heads/${TARGET}:refs/remotes/${REMOTE}/${TARGET}"
```

```sh
# cmd: fetch-head
git fetch --no-tags "$REMOTE" "refs/pull/${PR}/head"
```

| Platform | Git | Action |
| --- | --- | --- |
| Any | `unknown` | Report that inclusion is unconfirmed. Preserve all resources. |
| `MERGED` | `reachable` | Confirm inclusion. Assess synchronization and cleanup. |
| `MERGED` | `unreachable` | Preserve the state. Report the merge method conflict to the Owner. Never recreate, merge again or poll indefinitely. |
| `CLOSED` | `unreachable` | Preserve the state. Do not recreate or merge again. |
| `OPEN` | `unreachable` | Report that the Target lacks `H`, even if it contains an earlier Head. |
| `OPEN` or `CLOSED` | `reachable` | Report Git inclusion and the actual platform state separately. Never merge again or claim a platform merge. |

A Revert preserves ancestry. Check current behavior and outstanding acceptance separately.

## Synchronize and clean up

After confirmed Git inclusion, act within authorization. Report synchronization and each resource separately.
A blocked operation does not reverse inclusion or prevent other eligible cleanup.

### Synchronize the Target

Use only an available Worktree that already has the same local Target checked out.
Never force a switch or interrupt another task.
Pull by fast-forwarding to the freshly verified `T` after the fetch.
Preserve uncommitted changes, local-only Commits, divergence and unfinished operations.

```sh
# cmd: sync
(
  cd "$TARGET_WT" &&
  test "$(git branch --show-current)" = "$TARGET" &&
  changes=$(git status --porcelain --untracked-files=all --ignore-submodules=none) &&
  test -z "$changes" &&
  git merge-base --is-ancestor HEAD "$T" || exit 1
  for marker in MERGE_HEAD CHERRY_PICK_HEAD REVERT_HEAD rebase-merge rebase-apply BISECT_LOG sequencer; do
    file=$(git rev-parse --git-path "$marker") && test ! -e "$file" || exit 1
  done
  git merge --ff-only --no-autostash --no-overwrite-ignore "$T"
)
```

### Check each temporary resource

By default, remove each safe temporary resource from this task after applicable handoff and cleanup conditions hold.
Recheck ownership, current use and preservation of all work separately before each removal.
Protect the main Worktree, long-lived Branches, `support`, reused resources and resources with uncertain ownership.
Keep resources with uncommitted, unpushed or divergent work. Never remove resources still in use.
Skip absent resources. Do not recreate them.

**Remote Branch.** Check `source-tip` again. Keep the Branch if another open PR targets it.
If the original PR is still open, warn before deletion that GitHub can close it automatically.
Local edits or new local Commits do not block eligible remote removal.
Require the verified tip to equal `H`. On lease rejection, preserve the updated Branch.

```sh
# cmd: dependents
gh pr list -R "$REPO" --state open --base "$BRANCH" --json number,url,baseRefName
```

```sh
# cmd: delete-remote
(
  test -n "$H" && test "$BRANCH" != "$TARGET" &&
  test "$(git rev-parse --verify --end-of-options "${H}^{commit}")" = "$H" &&
  git push --force-with-lease="refs/heads/${BRANCH}:${H}" "$REMOTE" ":refs/heads/${BRANCH}"
)
```

**Temporary Worktree.** Run from a different Worktree.
Inspect all files first. A clean default status can hide untracked or ignored files.
Worktree removal can silently delete ignored files. If inspection fails, preserve the Worktree.

```sh
# cmd: remove-worktree
(
  (
    cd "$WT" &&
    test "$(git branch --show-current)" = "$BRANCH" &&
    test "$(git rev-parse --verify HEAD)" = "$H" || exit 1
    for marker in MERGE_HEAD CHERRY_PICK_HEAD REVERT_HEAD rebase-merge rebase-apply BISECT_LOG sequencer; do
      file=$(git rev-parse --git-path "$marker") && test ! -e "$file" || exit 1
    done
    changes=$(git status --porcelain --untracked-files=all --ignored --ignore-submodules=none) || exit 1
    test -z "$changes" || { printf '%s\n' "$changes" >&2; exit 1; }
  ) &&
  git worktree remove "$WT"
)
```

Only if every listed change is an ignored file, verify each backup or confirm safe disposal.
For example, confirm that a build cache can be regenerated. Protect any unbacked personal file.
If uncertain, keep the Worktree. Otherwise, recheck the contents immediately before this alternative.

```sh
# cmd: remove-disposable
(
  (
    cd "$WT" &&
    test "$(git branch --show-current)" = "$BRANCH" &&
    test "$(git rev-parse --verify HEAD)" = "$H" || exit 1
    for marker in MERGE_HEAD CHERRY_PICK_HEAD REVERT_HEAD rebase-merge rebase-apply BISECT_LOG sequencer; do
      file=$(git rev-parse --git-path "$marker") && test ! -e "$file" || exit 1
    done
    changes=$(git status --porcelain --untracked-files=all --ignore-submodules=none) || exit 1
    test -z "$changes" || { printf '%s\n' "$changes" >&2; exit 1; }
  ) &&
  git worktree remove "$WT"
)
```

**Local Branch.** After Worktree removal, recheck the exact tip and inclusion together.
The current Worktree can be on an unrelated Branch. Use the verified Target for the ancestry check.

```sh
# cmd: delete-local
(
  test "$BRANCH" != "$TARGET" &&
  test "$(git rev-parse --verify "refs/heads/${BRANCH}")" = "$H" &&
  git --no-replace-objects merge-base --is-ancestor "$H" "$T" &&
  git branch -D -- "$BRANCH"
)
```

## Exceptions

| Path | Differences from an ordinary PR | Prohibited actions |
| --- | --- | --- |
| Regular Release back to mainline | Follow the release Intent after freeze. First push the Tag at final candidate `R`. Then merge back by PR. Verify that the final Head reaches `R` and the latest remote mainline reaches that Head. After conflict resolution, verify integration separately. | Never apply ordinary Draft timing or Squash. Never mix in newer mainline before release, verify only the combined result, move the Tag, republish or bypass the PR. |
| Maintenance Hotfix | Follow the hotfix Intent. Create `support/<major.minor>` from the latest release Tag on that line. After independent Review and verification, merge locally to `support`. Consolidate. Push the final result with release materials. Confirm remote inclusion before tagging that result. Verify the remote and Tag before temporary cleanup. Keep `support`. | Never force push, set Branch Protection, require a PR for fixes or materials, or assume PR CI. Never treat a local merge as synchronization or the fix tip as the release point. Never move a pushed Tag or merge all of `support` back. |

On concurrent maintenance updates, preserve both sides. Integrate safely and verify the actual final result again.
Keep project CI and handoff even without a PR.
If existing protection blocks synchronization, preserve the state. Report to the Owner. Never change or bypass protection.
