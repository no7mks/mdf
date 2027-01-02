# Verify a change

1. In the target worktree, run `git rev-parse --show-toplevel`. Use that root for project files and all commands.
2. Read the relevant project instructions and the [project Reference](../references/project.md).
   Check `.mdf/config.yaml` and `.mdf/modules.yaml` in this worktree.
3. Identify the goal and stage from the request, caller and project instructions.
   If the caller requests only specific checks, run just those checks.
   Otherwise, use [Git Scope](../references/git-scope.md) and [test selection](../references/test-selection.md) to choose checks and assess local reuse.
   If a material choice remains unclear, ask the caller.
4. Select the applicable commands and manual procedures below.
5. Use the [verification Reference](../references/verification.md) for budgets, Capture, result interpretation and failure handling.
   For project CI, use [read-only observation](../references/pr-observe.md) to [judge the results](../references/test-selection.md#judge-project-ci).
   When applicable, check [Coverage](../references/coverage.md).
6. Report what the results establish for this target.

A verification request permits relevant local checks. MDF requires no remote, network or `gh` for local verification.
Check the prerequisites of the project commands themselves. Never publish or deploy.
Only edit code, tests, Test Tags or configuration within existing authorization.
If the request permits verification alone, report the proposed changes and reasons without editing files.
MDF needs remote access only to read PR or CI results.

## Select checks

The Repo must declare all five capabilities. A Module can declare any subset.
Several capabilities can share a Runner. Run only the checks needed for the requested work.

| Capability | What to verify |
| --- | --- |
| `build` | The project builds the required artifacts. A project without a separate build step can declare it inapplicable. |
| `lint` | The project meets its static rules. Valid configuration structure alone cannot establish this. |
| `quick` | Tests detect regressions early in development. |
| `smoke` | Basic regression checks pass before delivery. |
| `release` | The project passes its release suite, including scenarios that rarely run during development. |

Follow [Select a capability for verification](../references/project.md#select-a-capability-for-verification) for each requested capability.
If only a Repo command checks the whole project, run it directly.
If the Repo declares a placeholder, still run applicable Module commands. Report gaps in the remaining scope.
If a command checks only A, look for an actual check for B before reporting a gap there.
Never apply A's result to B.

### Handle gaps

Check declarations against the [Agent assessment](../references/project.md#agent-assessment).
Limit each gap to the scope it affects. Never count a placeholder as PASS.

- For a genuine `missing` capability, identify the check, scope and impact. Continue available verification. Delivery can continue.
- For a genuine `not_applicable` declaration, explain why. Do not repeatedly request that capability.
- Distinguish unselected or omitted checks, missing declarations, no-ops, broken commands, unavailable environments and execution failures.
  Never relabel them as placeholders. Investigate the cause. Restore existing capabilities within your authorization.
  Report remaining gaps without claiming that the checks passed.

### Avoid duplicate work

The Test Tags are cumulative by default. By default, `smoke` collects `quick` and `smoke`.
The `release` suite normally collects all three Tags.
Project filters and business Tags can change these sets.

Check what the actual commands, filters and project instructions include. Confirm the scope against the results.
Never infer PASS from a Tag name.
Within this verification, run a shared Repo command once for the Modules it checks.
If `smoke` already checks all required `quick` behavior, do not rerun it for the label.
If a filter excludes a required Case, check that behavior separately. Do not add unrelated Cases just because the sets differ.
Across rounds, [reuse valid local results](../references/test-selection.md#reuse-local-results).

## Manual verification

Find relevant procedures in `PROJECT.md`, linked guides and Module `docs`.
Follow the project's own steps. Retain actual observations.
If only a manual procedure exists alongside a placeholder, still follow it.
Report the declaration, observations and any discrepancy separately. Do not invent a command.

If a person must perform or confirm a step, refer it to that person.
Never supply an observation on their behalf.
Report pending steps as unexecuted. Count only observed success as PASS.
Treat an unexpected result as FAIL. Report an unavailable environment as an environment problem.

## Report to the caller

Use the project language and plain text. Explain the following as applicable.

- The target, actual scope, commands or manual steps, outcomes and requirements they establish.
- Placeholders, gaps, unexecuted checks and unresolved failures.
- Original failures, subsequent fixes and verification results.
- Time beyond a soft budget, interruptions and unfinished work.
- Owner decisions and their scope, and any Flaky Case moves and remaining risks.
- Results you reused and why they still apply.
- Actual project CI status and the object it tested.
- Coverage metrics, thresholds, results and collection problems.
