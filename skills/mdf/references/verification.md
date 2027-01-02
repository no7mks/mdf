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
