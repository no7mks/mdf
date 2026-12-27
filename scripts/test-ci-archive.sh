#!/usr/bin/env bash
# Offline regression for the release/v4.0.0 archive (#161).
set -euo pipefail
export GITHUB_REPOSITORY=no7mks/mdf GITHUB_BASE_REF=v4 GITHUB_HEAD_REF=release/v4.0.0
export BASE_SHA=0396091e HEAD_SHA=c2662142

git() {
  case "$1 $2" in
    'rev-parse c2662142^{tree}') echo 407fb022 ;;
    'show -s') echo "0396091e c2662142 ${preview:-407fb022}" ;;
    'diff --name-status')
      printf 'M\tCHANGELOG.md\nA\tchanges/4.0.0/release-notes.json\nR100\tchanges/unreleased/a.md\tchanges/4.0.0/a.md\n'
      if [[ $scenario == mixed ]]; then printf 'M\tgo.mod\n'; fi ;;
    'ls-remote origin')
      echo "${base:-0396091e} refs/heads/v4"
      if [[ $scenario == lightweight ]]; then echo "$HEAD_SHA refs/tags/v4.0.0"; return; fi
      echo "${peeled:-c2662142} refs/tags/v4.0.0^{}" ;;
    *) return 1 ;;
  esac
}
gh() {
  case "$2" in
    */releases/tags/v4.0.0)
      echo '{"tag_name":"v4.0.0","draft":false,"published_at":"2026-12-27"}' | jq "${release:-.}" ;;
    */actions/workflows/ci.yml/runs\?event=push\&branch=release/v4.0.0\&head_sha=c2662142\&per_page=1)
      [[ $scenario != denied ]] || return 1
      echo '{"workflow_runs":[{"id":52114225098,"event":"push","path":".github/workflows/ci.yml","head_branch":"release/v4.0.0","head_sha":"c2662142","status":"completed","conclusion":"success"}]}' |
        jq ".workflow_runs[0] |= (${run_filter:-.})" ;;
    */actions/runs/52114225098/jobs)
      jq -n '{jobs:[{run_id:52114225098,head_sha:"c2662142",name:"test",conclusion:"success",
        steps:[{name:"Checkout",conclusion:"success"},
          {name:"Check published archive against release push CI",conclusion:"skipped"},
          {name:"Run smoke",conclusion:"success"},{name:"Post Checkout",conclusion:"skipped"}]}]}' |
        jq ".jobs[0] |= (${job_filter:-.})" ;;
    *) return 1 ;;
  esac
}
export -f git gh
check() {
  local result rc=0
  result=$(scenario="$1" bash scripts/ci-archive.sh) || rc=$?
  echo "$1: exit=$rc run=$result"
  if [[ ${2:-1} == 0 ]]; then
    [[ $rc == 0 && $result == 52114225098 ]]
  else
    [[ $rc == "${2:-1}" && -z $result ]]
  fi || exit 1
}
check archive 0
GITHUB_HEAD_REF=ci/release-gh-repo check ordinary
GITHUB_HEAD_REF=release/v4.0.0-01 check invalid-semver
BASE_SHA=wrong check parents
preview=mismatch check tree
check mixed
base=updated check stale
peeled=wrong check tag
check lightweight
release='.published_at=null' check unpublished
check denied 4
run_filter='null' check missing 4
run_filter='.head_sha="other"' check sha 4
run_filter='.head_branch="support/4.0"' check branch 4
run_filter='.event="pull_request"' check event 4
run_filter='.conclusion="failure"' check failed 4
job_filter='.conclusion="failure"' check test-failed
job_filter='.conclusion="skipped"' check skipped
job_filter='.steps[2].name="Renamed"' check renamed 0
job_filter='.steps += [{name:"New check",conclusion:"skipped"}]' check incomplete
job_filter='.steps=[]' check empty
job_filter='del(.steps)' check missing-steps
job_filter='del(.steps[2])' check no-smoke
job_filter='.steps[1].conclusion="failure"' check probe-failed
job_filter='.steps[-1].conclusion="cancelled"' check cleanup-cancelled
check archive 0
