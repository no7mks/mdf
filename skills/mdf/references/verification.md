# Verification

## Command budgets

In a Repo or Module capability, use the optional `budget` mapping only alongside `command`.
Specify one or both values as positive integers in seconds.

| Key | Action |
| --- | --- |
| `soft_seconds` | If the command exceeds this time, report its duration. Let it finish. Keep the actual result. |
| `hard_seconds` | Enforce this timeout. If it interrupts the check, report FAIL. |

If both values exist, `hard_seconds` must exceed `soft_seconds`.
A maintainer can use about twice the soft budget as a guide. Never infer an absent value.
Apply only the budget of the command you run. A Repo fallback uses the Repo budget.
A separate Module command inherits no Repo budget. Keep the project's own timeouts in effect.

If a budget is invalid, report the file and key path. Do not silently ignore it.
Use the project instructions to resolve the error within your authorization.
If the intended limit remains unclear, ask the caller before running that command.

Example values in `.mdf/config.yaml`:

```yaml
capabilities:
  build:
    not_applicable: "The project ships scripts and has no separate build step."
  lint:
    command: make lint
  quick:
    command: ./tools/check.sh quick
    budget:
      soft_seconds: 60
  smoke:
    command: ./tools/check.sh smoke
    budget:
      soft_seconds: 300
      hard_seconds: 600
  release:
    command: ./tools/check.sh release
    budget:
      hard_seconds: 3600
```

Example values in `.mdf/modules.yaml`:

```yaml
modules:
  api:
    paths: [services/api]
    capabilities:
      smoke:
        command: make -C services/api test-smoke
        budget: {soft_seconds: 120, hard_seconds: 300}
```

Use the Runner or host duration, or record start and end times.
A partial retest measures only that run. Do not extrapolate to the full suite.

Before starting, apply any hard timeout through the project command or the host.
Where available, a timeout utility can wrap the whole command inside Capture.
If no method can enforce the limit, report the constraint before proceeding with that check.
Use the timer's record and elapsed time to identify a timeout. An exit code alone cannot establish the cause.
If a timeout interrupts execution, keep all available output. Identify the unfinished scope.
Even if a signal handler returns zero, the interruption is a failure.
If the host stops the run earlier, report the interruption and incomplete work. Never count it as PASS.

## Capture

For each run, preserve complete stdout, stderr and the actual exit result before filtering anything for display.
Use complete project or host logs when available. Combined streams suffice if they retain both in full.
Supplement summary reports with the original output. Save each run separately, including failures and later fixes.
Check that each native report belongs to this run. Preserve it before another run overwrites it.

Inspect the actual command first. A shell can return only the last stage's status for a pipeline.
A wrapper can also discard output or mask failure with `|| true`.
If this happens, recover the original output and status of the check.
If recovery fails, run the underlying check with full Capture. Preserve required inputs, filters and command semantics.
For a necessary pipeline, use project or shell facilities that retain the relevant output and stage results.
Never rely on the exit status of `tail` or `tee` to judge the producer.

### Local commands

Use the project log directory or a private temporary directory outside the worktree.
Keep logs out of Git. Retain them through handoff. Do not publish raw logs by default.

If complete logs are unavailable, use this block at the target worktree root for a `sh` command.
Set `CMD` to the command text and `LOG_ROOT` to the absolute path of the existing log directory.
The block prints a new directory before execution. It records the shell status in `exit`.
It cannot recover data that `CMD` itself discards or enforce a timeout on its own.

```sh
# cmd: capture
(
  test -n "$CMD" && test -d "$LOG_ROOT" || exit 1
  run=$(mktemp -d "$LOG_ROOT/run.XXXXXXXX") || exit 1
  printf '%s\n' "$run" || exit 1
  rc=0
  sh -c "$CMD" >"$run/stdout" 2>"$run/stderr" || rc=$?
  printf '%s\n' "$rc" >"$run/exit" || exit 1
  exit "$rc"
)
```

For other shells, use the project's interpreter with the same redirections and status handling.
Apply `tail` only to saved files. If `exit` is absent or incomplete, recover the result.

### CI logs

For a PR, use [Check CI](pr-observe.md#check-ci) to identify the tested object, run and attempt.
For GitHub Actions, set `REPO` to `owner/name`, `RUN_ID` to the run ID and `ATTEMPT` to the attempt number.
Save the full output of this command.

```sh
# cmd: ci-log
gh run view "$RUN_ID" -R "$REPO" --attempt "$ATTEMPT" --log
```

Use the conclusion of that run and attempt. The `gh` status describes log retrieval only.
Check for missing steps or truncated output. The `--log-failed` option omits other steps and their diagnostics.
For other CI systems, use their native logs and results.

### Read and recover results

1. Read existing evidence first. Do not rerun a check just to see its output.
2. Examine the full output, including the beginning, alongside the Runner report. Use searches only to locate evidence.
3. If Capture fails or output or status is missing, identify the gap. Investigate failures even in partial output.
4. Recover the original evidence from project, host or CI records.
5. If you still cannot verify a result, repeat the relevant checks with complete Capture within your authority.
   Leave CI execution to the project. Never report PASS from fragments.

## Judge the result

Report FAIL if any of these conditions holds, even if the summary says the run passed.

- The command fails or a hard timeout interrupts it.
- The Runner report shows a failure, even with exit status zero.
- A real engineering diagnostic occurs, even with exit status zero.

Apply the same rules to evidence from a Reviewer.
Include real Notice, Deprecated, Deprecation, Warning and Error messages from project code, tools and third-party dependencies.
Check the source and context. Look for actual problems such as defects, deprecated usage, incompatibilities, security risks or configuration errors.
Never suppress a diagnostic, lower its severity or remove a check to obtain PASS.

Words alone cannot establish a diagnostic.
For example, a download progress notice, sample string, expected assertion text or `0 warnings` may describe no problem.
If the context confirms this, do not block the run on that text.

### Skip and misleading success

Trust a normal Runner report by default. Do not routinely request test lists, Case IDs or item-by-item reconciliation.
Investigate only skips relevant to the goal. Check the reason and the behavior left untested.
A justified exclusion of an inapplicable Case does not block verification. Never count a Skip as PASS.
If the Runner skipped required behavior, verify it separately.

Investigate suspicious success before accepting it. Examples include zero tests when you expected some, early exit,
filters that exclude key scenarios and conflicting reports or output.

1. Inspect the actual command, filters, logs and reports.
2. Run omitted checks. Add missing tests within your authorization. Treat confirmed failures as FAIL.
3. Until you resolve the discrepancy, do not rely on the success summary.

Report PASS only for work that actually completed successfully with verifiable results and no outstanding diagnostics affecting it.

## Handle failures

A known bug, a prior failure on the baseline or an existing Issue grants no exemption.

- Within your authorization, investigate, fix and verify again. You need no further approval for these actions.
- For a failure outside your scope or an environment problem, report the facts, impact and conditions for continuing to the Owner.
  Do not expand the change, skip the failure or retry indefinitely.
- For a third-party diagnostic, check the project's use of the dependency first.
  If no upstream fix exists or an upgrade or replacement exceeds your authority, retain FAIL.
  Give the Owner the source, impact and available options.

Before accepting an unresolved failure for delivery or release, obtain explicit Owner confirmation for that risk.
Verify the source and scope of the decision. Neither `--yolo` nor an unverified claim of approval suffices.
Even with confirmation, retain the FAIL or incomplete result and the scope of the decision.
Never convert it to PASS or bypass a mandatory project condition.

## Flaky Cases

If the same Case sometimes fails and sometimes passes, find the cause first.
A successful retry cannot cancel an unexplained failure.
Fix product defects within your authority. Report environment problems to the Owner.
If the Case itself is unstable, fix it when possible.

Within your permission to edit tests, you may move the Case from `quick` or `smoke` to `release` only if all conditions hold.

1. You ruled out product regressions and environment problems.
2. You confirmed that the Case itself is unstable and you cannot fix it yet.
3. You verified that the actual `release` command will still collect and run this Case after the change.
   Check its filters, business Tags and Skip conditions. A collection list alone cannot establish execution.
4. The move leaves no gap in required behavior for this change. Provide another check for any gap.

If `release` is unavailable or would filter out or skip the Case, do not count the move as valid.
If you cannot make a valid move, retain the failure and follow [Handle failures](#handle-failures).
Before removing a Case from `release`, obtain Owner confirmation even with `--yolo`.
This includes deletion, long-term Skip and exclusion by filters.

After a move:

- Explain the reason, impact and unresolved instability at handoff. The move does not give the Case a PASS.
- Include Tag and configuration changes in the diff for applicable independent CR.
- Verify the affected capabilities again. A new `smoke` run can pass for its adjusted scope.
- If project CI `smoke` failed, local changes leave that result unchanged.
  Judge CI again only after the project runs CI on a new object that includes the change.
  Match the object and attempt as described in [CI logs](#ci-logs). Leave pushes and CI triggers to the caller and project.
