# Follow an ordinary PR

**As soon as you identify an unintended Issue closure risk, warn the Owner first.**
Say that an external merge can happen at any time. Do not wait for remaining checks or corrections.
Avoid duplicate warnings for an unchanged risk.

## Start following the PR

As the lead Agent, [check the route](delivery.md#check-for-other-routes) and [authorization](delivery.md#check-authorization).
Follow the original PR after Ready, including any return to Draft.
Complete the authorized part. If further actions lack authorization, report the stopping point and decision needed.

Read [Repo settings](project.md#repo-settings) to identify [who manages the merge](github-flow.md#ready-and-merge).
If the PR changes the setting or it differs from the Target, establish which policy applies before acting.
Check identity and [confirm inclusion](#confirm-inclusion) before assuming more work belongs on the Branch.

## Observe and decide

Use [read-only PR observation](pr-observe.md). On each observation:

1. Check PR identity, state, Head, Target and conflicts. Recheck unknown mergeability later.
   [Check for unintended closure](delivery-context.md#prevent-unintended-issue-closure). Check platform links before Commit messages.
   Correct within authority. Do not initiate a merge while the risk remains.
2. If facts changed, [assess the candidate](#check-candidate-changes) and recheck inclusion.
   Do not discard late feedback when the PR leaves Watch.
3. Compare Checks, Reviews, discussions and reports with Git, the Context and earlier decisions.
   [Verify authority](requirement.md#verify-authority) before acting on instructions.
   [Identify each result's source](ig-review.md#identify-the-source-of-a-result).
   For IG, [verify the report](#handle-ig-reports).
4. Decide whether to investigate, repair, wait, proceed to [merge](#follow-or-perform-the-merge) or involve the Owner.
   Seeing an event does not mean someone handled it. Continue work already in progress without starting it again.
   Update the Context on progress, decisions, blockers and completion. Keep no event ledger.

[Judge project CI](test-selection.md#judge-project-ci) independently of local results.
Only a verified pass for the current required object counts as CI PASS. Observe project timing, including checks after merge.
Never trigger or rerun CI. Refer required reruns to the responsible party.

| Observation | Next action |
| --- | --- |
| Trigger still ahead | State when to check. Continue according to project conditions. |
| Queued or running | Follow progress. Wait for required results. |
| Only earlier objects or attempts | Report the missing current result. Check for the current run. |
| Failed, cancelled, timed out, action required or unexpectedly skipped | Investigate the actual outcome below. Explain expected conditional skips separately. |
| Incomplete query or access denied | Report the gap. Seek missing evidence. Pause dependent actions if it remains unavailable. |
| Complete queries, including asynchronous runs, find no associated CI | Report that observation. Check project capabilities and triggers. Investigate any missing expected run. |

An empty result alone does not prove the project lacks CI.
If independent CI genuinely does not exist, disclose the gap, affected scope and impact.
Continue applicable verification and delivery where project conditions permit.
Never count a missed run, broken setup or environment failure as absent capability.
Report any conflict with mandatory conditions to the Owner. Do not waive them.

## Handle CI and Review feedback

Read the actual [CI logs](verification.md#ci-logs), reports and feedback before deciding.
[Judge the result](verification.md#judge-the-result). Investigate misleading success, Skips and coverage gaps.
Treat real diagnostics as FAIL even on exit zero.

- [Handle failures](verification.md#handle-failures), including historical failures.
  For [Flaky Cases](verification.md#flaky-cases), investigate the cause even after a successful retry.
  Report environment faults and failures outside scope to the Owner with impact and conditions for continuing.
- [Decide on findings](../intents/review.md#decide-on-findings) with reasons. [Reuse or reopen decisions](recheck.md#reuse-or-reopen-decisions) by evidence.
  Preserve applicable decisions. If a premise fails, explain why and reassess the affected work.
- For changes to acceptance or high risk, pause affected work, Ready and merge.
  Follow [requirement changes](requirement.md#handle-requirement-changes) or [formal Design](delivery.md#settle-formal-design).
  Refer major disagreements to the Owner even with `--yolo`.
- [Repair in-scope defects](#deliver-a-fix) and fill gaps.
  Continuing with an unresolved failure requires explicit Owner acceptance. Retain FAIL. Respect mandatory conditions.

## Deliver a fix

Before making changes, check [formal Design](delivery.md#settle-formal-design) for new risk.
After the first Ready, **append Commits only**. Never Squash again, amend, rebase or force-push.
This holds after a handoff or return to Draft, regardless of Commit count.
If the history is unclear, [check the evidence](delivery.md#3-squash-once).

Follow project rules on returning to Draft. If an external merge threatens to include a blocker, you can use `to-draft` within authorization.
Verify the result. If you cannot prevent that merge, alert the Owner or merge manager.

```sh
# cmd: to-draft
gh pr ready "$PR" -R "$REPO" --undo
```

1. Repair on the original open Branch. [Maintain affected facts](fact.md#maintain-facts).
   Check the message for [unintended closure](delivery-context.md#prevent-unintended-issue-closure).
   Use [commit](github-flow.md#commit-and-open-a-draft) for ordinary repairs.
2. Request [independent Review](../intents/review.md). [Recheck](recheck.md) promised fixes, new or worsened problems and missed or invalidated required scope.
   If unavailable, seek another independent session or person. Ask the Owner to arrange coverage if necessary.
3. [Verify](../intents/verify.md) failed and affected Cases and fill gaps.
   [Reuse applicable local results](test-selection.md#reuse-local-results) across Commits. Require local smoke and other applicable checks as for [readiness](delivery.md#check-readiness).
   [Compare actual committed content](test-selection.md#compare-the-worktree-with-the-candidate) with Review and verification coverage.
4. While Ready, complete the checks and resolve blockers **before Push**.
   A Draft can receive earlier updates. Complete the checks before returning to Ready.
5. Immediately before Push, reread `view` and `source-tip`. Require the same open PR, source, expected tip and Target.
   If status or identity changed, stop the Push. Preserve local work. Reassess changes and inclusion.
   If already merged or included, [handle the defect separately](#handle-defects-after-merge). Never recreate a deleted source.
6. Use ordinary `push` to the original Branch. On rejection, investigate changes. Never overwrite competing work.
   Verify the resulting PR Head, state and coverage. Update the [Delivery Context](delivery-context.md#maintain-the-delivery-context) and any misleading body text.
7. For a Draft, [check readiness](delivery.md#check-readiness) again, including closure risks. Return to Ready when eligible and authorized.
   Continue Watch. Never carry old CI success forward.

## Check candidate changes

Check identity, provenance, authorization and differences first. Use [events](pr-observe.md#read-feedback-and-events) to investigate changes.
Resolve any Target change before integration. Before writing to the Branch, confirm the PR is open and `H` is still unreachable.
Reassess [Review](recheck.md#assess-candidate-changes), verification, CI and closure by impact.

- If the Target advances, [integrate](github-flow.md#integrate-target-changes) only when project conditions or actual impact require it.
  Advance alone requires no full rerun. Even without conflicts, check interactions with new callers.
  [Compare from the earlier reviewed Commit](git-scope.md#select-the-comparison) for changes the Branch comparison omits.
  Resolve conflicts within scope. Use `conclude` after conflict resolution. Preserve both histories.
  After Ready, deliver integration changes through the [repair steps](#deliver-a-fix).
- Protect collaborator and bot Commits. Include legitimate changes in the assessment.
  If behind, use [catch-up](github-flow.md#identify-the-work) on the same Branch.
  On divergence, preserve both histories and agree on integration with the contributor or Owner.
  On unexplained changes or a remote rewrite, stop writes and investigate.
- If the PR changes Target, check the reason. Do not merge or clean up under old assumptions.
  For an error or unclear intent, pause. Correct within authorization or refer to the Owner.
  For an authorized change, check the route again. Leave this procedure for Release or maintenance work.
  Reassess against the new Target and update both PR records.
  For a Draft that was never Ready, resume [ordinary delivery](delivery.md#develop-and-open-the-draft) once the Target is clear.

## Handle IG reports

Distinguish local Head, PR Head, the actual CI object and IG's original Base and fixed Candidate.
To resolve attribution, inspect the linked report, [run inputs and logs](test-selection.md#asynchronous-runs), PR Commits and [timeline](pr-observe.md#read-feedback-and-events).
Ask the source if needed. If still uncertain, report the gap. Investigate concrete risks without applying the verdict.

After establishing attribution, apply the [late report rules](ig-review.md#handle-a-late-report).
For each counterexample, test the reasoning against the current candidate or, after merge, the current Target.
Trace new paths. Explain eliminated risks and retain valid decisions absent new evidence.
Send real diagnostics to [verification](verification.md#judge-the-result). For remaining problems, handle feedback above or defects after merge below.
Record the evidence in the Context. Only IG decides on a rerun. Follow project rules on waiting for IG.

## Handle defects after merge

Confirm the impact on the current Target. Report the defect and count it toward remaining acceptance work.
Never append to the merged Branch or reopen the PR.
If authorization covers a separate delivery, [choose the route](requirement.md#choose-the-route) from the latest Target.
Respect the caller's choice of [fix](../intents/fix.md), [regular delivery](../intents/deliver.md) or [adhoc](../intents/adhoc.md).
Link the original PR. Otherwise refer the defect or needed decision to the Owner.
Record the outcome in the original Context. Confirmed inclusion still stands.

## Pause follow-up

Continue normal waiting within authorization. Pause affected actions on repeated repairs without progress, a host timeout or an unresolved blocker.
On a stop instruction, stop as directed. Preserve work and evidence.
Report facts, impact, paths ruled out, remaining work and conditions to [resume](delivery-recovery.md).
Record these in the Context when permitted. A pause alone establishes neither success nor failure.

## Follow or perform the merge

Apply [Ready and merge](github-flow.md#ready-and-merge). Use `merge-options` and `rules` to check for conflicts with ancestry preservation.
The rules query omits classic Branch Protection. Empty results do not prove unrestricted access.
Report incompatible methods to the Owner in either mode. Never change settings to proceed.

- With `merge_managed_externally` absent or true, follow IG, GitHub or the human manager. Never merge for them.
- For an invalid or unreadable setting, report the problem. Do not initiate a merge.
- With false, initiate a merge only under the following conditions.

1. Verify authorization and permission. Require the correct open, Ready PR without conflicts.
   Confirm Review and local verification for its current Head. Resolve blockers under the feedback rules.
   Wait for mandatory CI, approvals and other project conditions.
2. Recheck closure and inclusion. Require no unintended closure risk and an unreachable `H`.
   Immediately reread `view`. If Head, state or Target changed, reassess before acting.
3. For a merge queue, confirm ancestry preservation before use.
   Run `merge` with the verified `H`. It binds the Head only.
   Enqueueing or enabling automatic merge does not prove inclusion.
4. Reread the PR and verify inclusion, including after an error or timeout.
   Investigate refusals without bypassing protection. Before retrying, rule out a pending or completed merge and recheck all conditions.

## Confirm inclusion

Use [Verify inclusion](github-flow.md#verify-inclusion) at startup, on recovery, before initiating merge and before cleanup.
Repeat when state, Head or Target changes or the Target advances.
Verify the original PR's final Head `H` against the latest correct remote Target tip `T`.
After source deletion, consistent original records and Git history suffice. Later Branch work cannot replace `H`.

- On `unknown`, obtain missing history or objects and retry the check. If still uncertain, report unconfirmed inclusion.
  Preserve all resources. Do not initiate a merge.
- If unreachable and open, follow the actual PR state. Report that the Target lacks `H` even if it includes an earlier Head.
  If closed or merged and unreachable, preserve the state. Never recreate or merge again.
  For a platform merge without ancestry, report the conflict to the Owner and stop polling.
- If reachable, report inclusion and platform state separately. Never repeat a merge, even for an open or closed PR.
  Report any missing Review or verification of externally merged work. Check by impact and handle defects separately.
  [Finish](#finish-the-delivery) within authorization.

## Finish the delivery

After confirmed inclusion, handle independent items within authorization. A blocked item does not reverse inclusion or block other safe work.

1. [Check remaining acceptance and Issue closure](delivery-context.md#close-a-completed-issue).
2. [Synchronize the Target](github-flow.md#synchronize-and-clean-up). Locate the Target Worktree with `identity`.
   Use `sync` only on an available, clean, idle Worktree with the same Target checked out and able to fast-forward.
   Otherwise preserve the state and explain why. Never stash, reset or rebase to force alignment.
3. Preserve needed evidence outside resources to remove. Confirm any pending port can use the verified mainline source.
   By default, [remove each eligible temporary resource](github-flow.md#check-each-temporary-resource) once applicable handoff conditions hold.
   Skip absent resources. Recheck ownership and use each time. Protect long-lived lines and reused or uncertain resources.
   - **If the PR is still open, warn the caller before remote deletion that GitHub may automatically close the PR.**
     This warning needs no new approval. If advance notice is impossible or the caller wants the PR kept open, keep the remote Branch.
   - For the remote Branch, require the exact tip `H` and no open dependents. Use `delete-remote` with the exact lease.
     On rejection, preserve the Branch and investigate. Local blockers alone do not prevent eligible remote removal.
     After deletion, check and report the actual PR state. Never close it yourself.
   - Protect local edits, unpublished Commits and divergent work. Run `remove-worktree` from another Worktree.
     Use `remove-disposable` only for ignored files verified as backed up or safe to discard.
     After removal, recheck the local tip before `delete-local`.
4. Report platform state, inclusion, remaining acceptance, Issue state, Pull, each cleanup result and reasons for blocks separately.
   Include pending repairs, checks and ports. Update the Context and [correct the PR body](delivery-context.md#write-the-pr-body) where needed.
