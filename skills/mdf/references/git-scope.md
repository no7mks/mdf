# Git Scope

Run these read-only commands at the Worktree root. Use local objects only.
The caller verifies the remote and supplies any missing objects separately.
Do not fetch or change refs. Leave Module selection, test coverage and acceptance to the caller.

| Variable | Value |
| --- | --- |
| `REF` | A revision to resolve, such as `HEAD`, a baseline or the verified Target |
| `HEAD_SHA` | Full SHA of the selected endpoint Commit, usually `HEAD` |
| `TARGET_SHA` | Full SHA of the verified Target Commit |
| `BASE` | Full SHA of the selected baseline |
| `FILE` | Repository-relative file path in the endpoint tree |
| `TAG` | Exact name of the previous release Tag on this line |

## Check local Git

Use Git 2.45.0 or later for these commands and `local-messages`.
Check the installed build before use. If the version is older or the command fails, stop only the affected operation.
Report the required version and option. Ask the caller to use a supported build.

```sh
# cmd: local-git
(
  git --no-lazy-fetch version ||
    { echo "Use Git 2.45.0 or later with --no-lazy-fetch for local reads." >&2; exit 1; }
)
```

Keep both safeguards on each command. Git 2.45.0 can still request missing blobs despite `--no-lazy-fetch`.
An empty `GIT_ALLOW_PROTOCOL` blocks all Git transports for that command.
If a required object is missing or Git reports a transport error, stop. Report incomplete coverage.
Ask the caller to supply the missing objects separately. Never retry without the safeguards.

## Check the context

All Scopes can run in a dirty Worktree.
For Check or Review with a Scope other than `dirty`, require a clean Worktree.
Check only the Worktree in use. Ignored files do not count.
Do not apply this condition to `smart` or to structure checks during Init or Upgrade.

```sh
# cmd: scope-status
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch status --porcelain --untracked-files=all --ignore-submodules=none
```

For committed Scopes, resolve the endpoint first. Save the result as `HEAD_SHA`.
Repeat for each input revision. Reject missing or ambiguous inputs, including a Branch and Tag with the same short name.
Use a qualified ref to resolve ambiguity. Never substitute a different baseline or report an empty range on error.

```sh
# cmd: resolve
(
  sha=$(GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch -c core.warnAmbiguousRefs=true rev-parse --verify --end-of-options "${REF}^{commit}" 2>&1) || { echo "$sha" >&2; exit 1; }
  case "$sha" in
    ''|*[!0-9a-f]*) printf '%s\n' "$sha" >&2; exit 1 ;;
    *) printf '%s\n' "$sha" ;;
  esac
)
```

Report the actual baseline and endpoint. Exclude Worktree edits.
If history is shallow, flag incomplete history and possible gaps in the merge-base calculation.
Give the net diff when both trees are available.

```sh
# cmd: scope-depth
(
  shallow=$(GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch rev-parse --is-shallow-repository) || exit 1
  if test "$shallow" = true; then
    echo 'Shallow repository: history and merge bases may be incomplete.' >&2
  fi
)
```

## Select the comparison

- `against` — Resolve the caller's explicit baseline as `BASE`. Compare the two endpoints directly, even after divergence.
- `branch` — Resolve the current Target as `TARGET_SHA`. Use the single merge base below as `BASE`.
  This includes the first Branch Commit. It excludes changes unique to the Target.
  After integration, the merge base can advance. For a fixed starting point, use `against`.
  If there is no common ancestor or there are multiple bases, stop. Report the problem.

```sh
# cmd: branch-base
(
  bases=$(GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch merge-base --all "$TARGET_SHA" "$HEAD_SHA") ||
    { echo 'Cannot find a common ancestor.' >&2; exit 1; }
  case "$bases" in
    *[[:space:]]*) echo 'Multiple merge bases.' >&2; exit 1 ;;
  esac
  printf '%s\n' "$bases"
)
```

- `previous-release` — Ask the caller for the previous Tag from the release records for this line.
  Never infer it from a version number, the newest Tag in the repository or the current release Tag.
  Resolve even an annotated Tag to a Commit. Use the result as `BASE`.

```sh
# cmd: release-base
(
  GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch check-ref-format "refs/tags/${TAG}" &&
  GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch rev-parse --verify --end-of-options "refs/tags/${TAG}^{commit}"
)
```

Only if the caller confirms a first release, use the empty tree as `BASE`.
A missing Tag, a name mismatch or incomplete history cannot establish a first release.

```sh
# cmd: first-base
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch hash-object -t tree /dev/null
```

### Report net changes and history separately

Compare the endpoint trees for all three comparisons.

```sh
# cmd: net-diff
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch diff --no-ext-diff --no-textconv "$BASE" "$HEAD_SHA" --
```

An empty diff can hide a change and its reversal.
List Commits reachable from the endpoint but outside the baseline history. Avoid the symmetric difference.

```sh
# cmd: history
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch rev-list "${BASE}..${HEAD_SHA}" --
```

For a first release, use this history instead. Include the root Commit.

```sh
# cmd: first-history
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch rev-list "$HEAD_SHA" --
```

## `full`

List all tracked paths at the endpoint, including unchanged files. Read each required file from that tree.

```sh
# cmd: full
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch ls-tree -r --name-only "$HEAD_SHA"
```

```sh
# cmd: read-file
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch show --no-ext-diff --no-textconv "${HEAD_SHA}:${FILE}"
```

## `dirty`

Report uncommitted work relative to the current `HEAD`.
Before the first Commit, the staged diff starts at the empty tree.
Check both layers, including deletions. A Worktree edit can reverse a staged change.
List untracked files except ignored files. A clean result can be empty.

```sh
# cmd: staged
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch diff --no-ext-diff --no-textconv --cached --ignore-submodules=none --
```

```sh
# cmd: unstaged
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch diff --no-ext-diff --no-textconv --ignore-submodules=none --
```

```sh
# cmd: untracked
GIT_ALLOW_PROTOCOL= git --no-optional-locks --no-lazy-fetch ls-files --others --exclude-standard
```
