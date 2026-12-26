#!/bin/sh
set -eu
unset MDF_TEST_TIER MDF_PERF_10K
cd "$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"

INTERNAL_PURE='./internal/changelog ./internal/check ./internal/config ./internal/dispatch ./internal/errcode ./internal/fact ./internal/factindex ./internal/forge ./internal/gitprobe ./internal/review ./internal/scope ./internal/store ./internal/testutil ./internal/verify'
GH_RE='^Test(ResolvePR|Pagination|IGWorkflow|WorkflowAttempt|ReviewsAndComments|ErrorClassification|EdgeCases|CrossChannel|ObservedGitHubPR|B1Counterexamples|FetchCommitChecks)'
GL_RE='^TestGitLab(PRAndCommitChecks|TimestampFormatSanity)$'
PR_RE='^TestWatch'
ROUTE_RE='^Test(Evaluate|NormalizeStage)'
WT_RE='^Test(CanonicalPathAndDeriveSlug|PrepareHintsUnit|WorktreeLayerDAGImports)$'
CMD_RE='^Test(Registry|Execute|ProductionDeps|Parse(Status|Check|Verify|CR|FAFU|PRWatch)|Run(Status|Check|Verify|CR)|SelfRepoCheck|StatusP12|Step2DPkgDAG|CLIPRWatch|PRWatchStaleHead|E2E(StaticBinaryHelp|SelfRepoCheck|CR)|Git(Unknown|InvalidFlag|HelpUsage|Malicious|Status|Check|DistSource|Verify|CR|Fact|Consolidate|PRWatch|HintsReadOnly))'

run_go_test() {
  log="$(mktemp)"
  rc=0
  go test "$@" >"$log" || rc=$?
  cat "$log"
  if [ "$rc" -eq 0 ] && grep -q 'no tests to run' "$log"; then
    echo "error: empty test selection (no tests to run): go test $*" >&2
    rc=1
  fi
  rm -f "$log"
  return "$rc"
}

run_internal() {
  op="$1"; shift
  # shellcheck disable=SC2086
  run_go_test "$@" -count=1 -timeout=60s "$op" '^Test' $INTERNAL_PURE
  run_go_test "$@" -count=1 -timeout=60s "$op" "$GH_RE" ./internal/forge/github
  run_go_test "$@" -count=1 -timeout=60s "$op" "$GL_RE" ./internal/forge/gitlab
  run_go_test "$@" -count=1 -timeout=60s "$op" "$PR_RE" ./internal/pr
  run_go_test "$@" -count=1 -timeout=60s "$op" "$ROUTE_RE" ./internal/route
  run_go_test "$@" -count=1 -timeout=60s "$op" "$WT_RE" ./internal/worktree
}

run_base() {
  op="$1"; shift
  CGO_ENABLED=0 run_internal "$op" "$@"
  CGO_ENABLED=0 run_go_test "$@" -count=1 -timeout=60s "$op" '^Test' ./skills/mdf
  CGO_ENABLED=0 run_go_test "$@" -count=1 -timeout=60s "$op" "$CMD_RE" ./cmd/mdf
}

mode="${1:-all}"
[ "$#" -gt 0 ] && shift
case "$mode" in
  all)
    out="$(mktemp -d)"
    trap 'rm -rf "$out"' EXIT
    CGO_ENABLED=0 go build -o "$out/mdf" ./cmd/mdf
    "$out/mdf" help >/dev/null
    go vet ./...
    run_base -run "$@"
    CGO_ENABLED=1 run_internal -run -race "$@"
    ;;
  base) run_base -run "$@" ;;
  race) CGO_ENABLED=1 run_internal -run -race "$@" ;;
  list) run_base -list -p 1 "$@" ;;
  *) echo "usage: $0 [all|base|race|list] [go-test-flags...]" >&2; exit 2 ;;
esac
