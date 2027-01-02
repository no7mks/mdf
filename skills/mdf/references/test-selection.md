# Test selection and local reuse

## Find the affected scope

Use [Git Scope](git-scope.md) to identify the range. State the actual baseline and endpoint or the worktree under test.
If a revision is missing or ambiguous, resolve it before drawing conclusions. Never assume an empty diff.

Determine the impact from the goal, diff, actual callers, tests, shared dependencies and configuration.
Use [Module paths, dependencies and documents](project.md#modules) as leads. Trace calls even without a `depends_on` entry.
You need no complete dependency graph or assignment of every file. Review and verification can have different scopes.

- For an unassigned shared script, check the callers that use it.
- If you cannot narrow the impact or the project has no Modules, use applicable Repo checks.
- For wording changes without operational impact, run only applicable project checks, such as `lint`.
  An unassigned file alone requires no full run. Check whether builds, tests or running software consume the text.

## Select checks with smart

During development, use `smart` to select checks by impact. The project need not declare a `smart` command.

1. Start with affected behavior. Select applicable `build`, `lint`, `quick` and specific Cases.
2. [Select each capability](project.md#select-a-capability-for-verification) for the relevant Modules or Repo.
   You can select business Tags or deeper tests directly. Use native Runner options that preserve required inputs and behavior.
3. If changes cross Modules, results look abnormal or the impact remains unclear, expand the scope.
   Include the whole Repo when necessary.

## Compare the worktree with the candidate

Follow [Check the context](git-scope.md#check-the-context).
For a delivery check with a committed Scope, require only the current worktree to be clean.
Ignore other worktrees and ignored files for this condition.
If this worktree needs attention, tell the caller. Never stash, reset or clean up user work on your own.

You can use `smart` in a dirty worktree. You can combine a committed range with the [dirty scope](git-scope.md#dirty).
Check staged and unstaged changes separately, including deletions. Include untracked files that Git does not ignore.
Structure checks during Init or Upgrade also permit a dirty worktree.

A committed diff excludes local edits. Local commands use the actual worktree.
Before applying a result to delivery, compare what ran with the intended candidate, including the actual remote PR Head where applicable.
Check for uncommitted or unpushed dependencies. A run with an extra fix cannot establish PASS for a candidate without that fix.
If the candidate includes the same edits or they cannot affect the result, consider [local reuse](#reuse-local-results).
Retest the affected differences.

## Verify before Ready

For ordinary PRs, the caller opens a Draft at the first substantive push within authorization.
Development checks need not meet Ready conditions first.
Apply the same requirements to `adhoc` and Upgrade. The `--yolo` option gives no exemption.

Before first Ready, the caller obtains the necessary local Review. Check the actual candidate as follows.

1. Obtain a local `smoke` PASS for at least the affected Modules. A partial `quick` run alone is insufficient.
   If no Module or Repo behavior changes, follow applicable project checks without adding a `smoke` requirement for wording alone.
2. Check which `build`, `lint` and `quick` results the project and the change require.
   [Avoid duplicate work](../intents/verify.md#avoid-duplicate-work). Run and pass any necessary checks that `smoke` omitted.
   Leave unrelated exclusions alone. Never disregard a known failure because `smoke` passed.
3. [Handle gaps](../intents/verify.md#handle-gaps) for each affected scope. Continue with available checks.

The caller handles the one Squash before first Ready. Fewer than two eligible Commits need no rewrite.
After Squash or a later repair Commit, reassess results by impact.
Target movement alone requires no full rerun. After integration, check interactions with new callers even without a textual conflict.

## Judge project CI

Project CI independently runs `smoke` for the whole Repo. Local and CI results cannot replace each other.
Report local readiness separately. The project determines triggers, reruns and merge policy. MDF adds no CI deadline for Draft or Ready.

1. Identify the local Head and the current candidate. Read the project rules and workflow for the required CI target and trigger.
2. For a PR, use [Check CI](pr-observe.md#check-ci) for the current Head.
   Match the workflow, event, run and latest attempt. Distinguish a conditional Draft skip from a later run on the same Head.
3. Check the actual checkout and tested content in the workflow and logs. The run's `head_sha` alone can mislead.
   For example, a `pull_request` run can test a merge with the Target.
   Accept that object if the project requires that merge result and it includes the current Head.
4. Read the complete [CI logs](verification.md#ci-logs) and reports for the matching attempt.
   [Judge the result](verification.md#judge-the-result), including diagnostics and applicable [Coverage](coverage.md#judge-coverage).
   If a retry follows a failure, inspect the logs for both attempts. Success cannot clear an unexplained failure.
   Apply [failure handling](verification.md#handle-failures) and the [Flaky Case rules](verification.md#flaky-cases).

### Asynchronous runs

A `workflow_dispatch` run on mainline can test a different Commit. A query by PR Head can miss it.
Look for run links in checks. If a PR exists, also check [PR feedback](pr-observe.md#read-feedback-and-events).
If necessary, set `REPO` to `owner/name` and `WORKFLOW` to the project workflow name, file or ID.

```sh
# cmd: dispatch-runs
gh run list -R "$REPO" --workflow "$WORKFLOW" --event workflow_dispatch --limit 20 --json databaseId,event,headSha,headBranch,attempt,status,conclusion,displayTitle,createdAt,url
```

If the limit hides possible matches, expand the query or disclose incomplete results.
Use titles and times as leads only. Confirm the tested candidate from inputs, logs or artifacts.
A successful request or trigger job proves nothing about the result of the dispatched run.
Apply the same CI checks to that run only if it serves as project CI `smoke` and actually runs it.

Report IG separately with its Base and fixed Candidate. IG review cannot replace local verification or project CI.
An old report cannot establish the current verdict. Give the caller the original references and any uncertainty for follow-up.

### Report the CI outcome

Report CI PASS only when project CI actually ran and passed the required checks for the current object.
For each other state, explain what you observed.

| Observation | Report |
| --- | --- |
| Trigger point still ahead | Expected trigger and work yet to start |
| Queued or running | Pending work |
| Complete queries with no matching CI | No associated CI |
| Access denied, failed query or truncated results | What you could not check |
| Failure, cancellation, timeout, action required or unexpected Skip | Actual outcome and affected scope |
| Only old results | Their object or earlier attempt |

## Reuse local results

Keep the original acceptance goal. For each local result, assess all changes since that run, across as many Commits as necessary.
Never carry a prior CI success forward as the current CI result.

Reuse a result only when all conditions hold.

- The original command has complete [Capture](verification.md#capture). For manual steps, you have the actual observations.
- The relevant work [passed](verification.md#judge-the-result). No report failure or unresolved real diagnostic invalidates it.
- Subsequent changes leave the result applicable to the current candidate.

Exclude Skips, placeholders, suspicious success summaries, interrupted checks and failures even if the Owner accepted the risk.
Exceeding a soft budget alone leaves a PASS valid.
An isolated failed Case leaves other verifiable passes in the batch intact.
If a diagnostic involves a shared environment, establish its reach before reusing results.

A handoff, Compaction, Squash or SHA change alone does not invalidate results.
If evidence is unclear, check existing materials first. Then fill only the remaining gaps.

1. Rerun failed and affected Cases. Include new, omitted and unverifiable required behavior.
2. Repeat failed or affected `build` and `lint` checks.
3. If the Runner cannot select individual checks, run the smallest available set that fills the gap.
4. Expand for shared fixtures, configuration, environment or caller contracts that affect more work.

## Hand over results

Use the project language and existing materials. Explain the candidate, actual scope, new runs, reused results and reasons for reuse.
Include outcomes, unresolved work and relevant CI and Coverage findings.
No Case inventory, standard report or saved SHA, Tree or Digest is necessary.

For an ordinary PR, the lead Agent records results in the [Delivery Context](delivery-context.md#maintain-the-delivery-context).
For `support` without a PR, give the caller the same information for an accessible handoff. Do not create a PR for it.
Leave independent CR, Test Review and review of missed tests to [independent Reviewers](../intents/review.md).

Example handoff:

> This round reran only the refund rounding Case. It passed.
> The earlier full run passed the other 999 Cases. The fix changed only the rounding Case's data, so those results still apply.
> CI has yet to start for the new Head.

## Verify a release candidate

Identify the release type, target line, current cycle and candidate with the caller.
`R` is the final Commit with release materials that the release Tag must reference.
Leave release operations to the caller.

| Path | First round in this cycle |
| --- | --- |
| Regular release | Run the full applicable `release` suite on the frozen release branch. |
| Full Hotfix (default) | Before Local Merge, run the full applicable `release` suite on the fix candidate for the target line. |
| Hotfix with `--quick` | Only with explicit Owner authorization for this Hotfix, select `release` checks by risk before Local Merge. |

Urgency, previous approval and `--yolo` do not authorize `--quick`.
If you cannot verify authorization, report gaps against full mode.
For a full Hotfix, the caller obtains an independent Release Review before Local Merge.
Only an authorized `--quick` Hotfix can omit that Review.
Check risks from that Review that the suite missed.
Both Hotfix modes retain independent CR and local `smoke` before Local Merge, independent project CI `smoke` and verification of `R`.

- Never credit development runs, a previous cycle or the source line toward the full first round.
  Verify each port on the actual target line.
- Apply [gap handling](../intents/verify.md#handle-gaps) to each capability.
  Even with a Repo placeholder, run applicable Module suites.
  Never reclassify failed, missed or broken checks as placeholders or switch to `--quick` to bypass them.
- If this cycle's local `release` run on this line actually checked the necessary `smoke` behavior and passed, avoid repeating it.
  Fill gaps from filters, including required `build`, `lint`, `quick` and `smoke` checks.
- Apply the [Coverage rules](coverage.md) for the selected path.
  Neither `--quick` nor `--yolo` grants permission to accept unresolved failures.

After the first round, [accumulate valid local results](#reuse-local-results) through `R`.
Reassess the actual release contents after Local Merge, Consolidate or concurrent integration.
For wording changes, check facts and rendering. For configuration that ships, also retest affected behavior.
A fix branch tip alone cannot establish the final result.

Explain whether the evidence suffices for `R`. Keep local Head, IG Candidate and `R` distinct.
Testing only a merge with newer mainline code cannot establish PASS for `R`.
After publication, verify merge conflicts and interactions separately on the integrated result.

## Judge CI on support

Without a PR, check the actual triggers for the maintenance line in either Hotfix mode.
Use the candidate Commit as `HEAD_SHA` in [Check CI](pr-observe.md#check-ci).
Skip PR feedback queries. Find the run through Commit checks, handoff materials or [`dispatch-runs`](#asynchronous-runs).
Follow [Judge project CI](#judge-project-ci) for the actual run, including asynchronous runs.

- If only a push to `support` or a Tag push triggers CI, report when it has yet to run.
  Missing PR CI alone cannot block Local Merge. Check the result after the trigger.
- If CI should have started but did not, investigate. If the line has no independent CI, report the gap and impact.
  Refer the decision to the Owner. Never waive independent `smoke` or require a PR to supply it.
- If the trigger cannot meet a mandatory prepublication condition, report the conflict before tagging.
- Report known failures even when the project permits asynchronous checks.
  A failure before tagging stops publication. After a repair, verify the new candidate and its CI.
  For a failure after publication, report the impact on the published version. Never move the Tag.

The caller determines Tag timing under the project and release rules.
