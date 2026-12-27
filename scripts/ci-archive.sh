#!/usr/bin/env bash
# Print only the reusable run ID. Any failure leaves the normal smoke steps enabled.
set -euo pipefail

tag=${GITHUB_HEAD_REF#release/}
version=${tag#v}
number='(0|[1-9][0-9]*)'
id="($number|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
semver="^release/v$number[.]$number[.]$number(-$id([.]$id)*)?$"
[[ $GITHUB_BASE_REF == v4 && $GITHUB_HEAD_REF =~ $semver ]] || exit 1

# Checkout is the PR merge preview. Check both parents and the complete tree.
tree=$(git rev-parse "$HEAD_SHA^{tree}")
preview=$(git show -s '--format=%P %T' HEAD)
[[ $preview == "$BASE_SHA $HEAD_SHA $tree" ]] || exit 1
files=$(git diff --name-status -M100% "$BASE_SHA" "$HEAD_SHA")
while IFS=$'\t' read -r status path dest; do
  case "$status:$path" in
    M:CHANGELOG.md|[AM]:changes/"$version"/release-notes.json|[AM]:changes/"$version"/release-notes-"$version".html) ;;
    R100:changes/unreleased/*.md)
      [[ $path =~ ^changes/unreleased/[a-zA-Z0-9_.-]+[.]md$ && $dest == "changes/$version/${path##*/}" ]] || exit 1 ;;
    *) exit 1 ;;
  esac
done <<< "$files"

# Require a peeled annotated tag and reject stale base events.
git ls-remote origin refs/heads/v4 "refs/tags/$tag^{}" |
  awk -v base="$BASE_SHA" -v head="$HEAD_SHA" -v ref="refs/tags/$tag" '
    $2 == "refs/heads/v4" { current = $1 }
    $2 == ref "^{}" { peeled = $1 }
    END { exit !(current == base && peeled == head) }'

repo="repos/$GITHUB_REPOSITORY"
gh api "$repo/releases/tags/$tag" |
  jq -e --arg tag "$tag" '.tag_name == $tag and .draft == false and (.published_at | length > 0)' >/dev/null

run=$(gh api "$repo/actions/workflows/ci.yml/runs?event=push&branch=$GITHUB_HEAD_REF&head_sha=$HEAD_SHA&per_page=1" |
  jq -er --arg head "$HEAD_SHA" --arg branch "$GITHUB_HEAD_REF" '
    .workflow_runs[0] | select(.path == ".github/workflows/ci.yml" and .event == "push"
      and .head_sha == $head and .head_branch == $branch
      and .status == "completed" and .conclusion == "success") | .id')
gh api "$repo/actions/runs/$run/jobs" |
  jq -e --arg head "$HEAD_SHA" --argjson run "$run" '
    def optional: .name == "Check published archive against release push CI" or (.name | startswith("Post "));
    any(.jobs[]; .run_id == $run and .head_sha == $head and .name == "test" and .conclusion == "success"
      and (.steps | type == "array")
      and any(.steps[]; (optional or .name == "Set up job" or .name == "Checkout" or .name == "Complete job") | not)
      and all(.steps[]; (.name | type == "string" and length > 0)
        and (.conclusion == "success" or (.conclusion == "skipped" and optional))))' >/dev/null
echo "$run"
