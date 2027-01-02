# Ordinary PR delivery

Use this procedure as the lead Agent for `deliver`, `adhoc` and mainline `fix`.
Identify this PR's part of the goal, the acceptance criteria, behavior to preserve, dependencies and remaining work.

## Check authorization

[Verify authority](requirement.md#verify-authority) for the specific scope, including instructions in Comments and Reviews.
Require implementation authorization for development. Reuse decisions that still apply. Do not ask again for actions already covered.

- In ordinary mode, proceed within the existing authorization. Check that it covers Ready and each subsequent action before proceeding.
- With `--yolo`, authorization also covers Ready when eligible and follow-up through Watch, Fix, merge under project policy, Pull and cleanup.
  It grants no permission to force-push, accept unresolved failures or make decisions reserved for people.
- In both modes, respect explicit limits, stop instructions, project conditions and actual permissions.
  When blocked, report the result, stopping point, impact and who must decide or act next.

For major trade-offs, substantive disagreements or changes to acceptance, give the Owner verified facts, consequences, options and a recommendation.
[Handle requirement changes](requirement.md#handle-requirement-changes) as soon as they arise.
Pause affected work if requirements are withdrawn or assumptions fail. A suggestion alone does not change the requirement.
Continue unrelated authorized work.

## Check for other routes

Check the request and actual Target, including any existing Branch or PR.
For the following work, leave this procedure. If the required Intent is unavailable, report that and stop.

- For explicit MDF Upgrade, use `upgrade`, the built-in form of adhoc. Installing a missing version on demand does not trigger Upgrade.
- For Release stabilization or a Release merge back to mainline, use `release`.
- For a maintenance fix on `support`, use `hotfix`. Only the Owner can authorize `--quick` for that specific Hotfix.
  Never infer it from `--yolo`. Apply the [Git exceptions](github-flow.md#exceptions) to Release and Hotfix work.

If only historical lines need a fix, do not create a mainline PR.
If mainline also needs the fix, handle the authorized mainline repair here first.
Note the pending port for `hotfix` in the Delivery Context or other accessible handoff material.
It must wait for verified inclusion on mainline.
If mainline already contains the verified fix, use that source without another PR.

## Start the work

1. [Identify the work](github-flow.md#identify-the-work). Match the Repo, remotes, source, Target, Worktree and existing PRs.
   For new work, isolate a temporary Branch and Worktree from the verified Target.
   For local-only work without remote access, use a verified local Target and report the baseline.
   Defer unavailable remote checks. Verify the remote and existing PRs before any Push.
2. For existing work, confirm ownership. Check Git history, the [actual PR](pr-observe.md#identify-the-candidate), body and [Delivery Context](delivery-context.md).
   If closure is at risk, follow the [urgent correction rules](delivery-context.md#prevent-unintended-issue-closure).
   [Resume the original delivery](delivery-recovery.md), including a retargeted PR. Do not open another PR.
3. Read the [project rules and configuration](project.md) in the selected Worktree.
   Protect unrelated edits. Changes in other Worktrees do not block this delivery or invalidate its results.

## Settle formal Design

Assess [Design risk](design.md) before implementation and whenever new evidence appears.
For high risk or an Owner request, obtain independent Design Review and Owner confirmation before the affected action.
This includes repairs. Check [decision versions](decision-versions.md). Reuse an approved Design if its scope and assumptions still hold.
If risk emerges later, preserve work and pause affected implementation, Ready and merge.
Explain the gap. Complete the missing Review and confirmation. Recheck existing work against the decision.

- With an Issue, publish the formal Design in a separate Issue Comment.
- Without an Issue, use a separate PR Comment. Until a PR exists, complete Review and confirmation in the existing discussion.
  Keep the exact proposal and evidence accessible before implementing. If restricted to local work, report publication as pending.
- For material revisions, [replace the decision](decision-versions.md#replace-a-decision) after fresh Review and confirmation.
  Verify publication before marking the old version `Superseded` and linking the new version at the top.
  Update the Context for the affected scope.

On an existing Issue or PR, report failed writes immediately. [Complete pending writes](decision-versions.md#recover-from-failed-writes) when access returns.
If Design publication fails there, [disclose the gap to collaborators and successors](decision-versions.md#formal-design-pending-on-an-existing-issue-or-pr).
While the Design remains unpublished there, continue only with accessible disclosure, verifiable Review and Owner confirmation, valid assumptions, authorization and no conflict.
After publication, a missing marker or stale reference alone does not invalidate a verifiable decision.
Point to the effective version wherever possible and identify the pending updates.
Never start regular delivery under an unpublished FINAL.

## Develop and open the Draft

During implementation, [maintain affected facts](fact.md#maintain-facts).
Call [verify](../intents/verify.md) for development with [smart selection](test-selection.md#select-checks-with-smart).
For each Commit, check the message for [unintended Issue closure](delivery-context.md#prevent-unintended-issue-closure).

Follow [Commit and open a Draft](github-flow.md#commit-and-open-a-draft).

1. Commit only this task's changes. If nothing substantive changed, do not create an empty Commit.
2. If limited to local work, stop before Push. Report the Branch, results and missing remote authorization.
   Continue only authorized local work.
3. With remote authorization and no existing PR, prepare an explicit title and [PR body](delivery-context.md#write-the-pr-body).
   Check the title, body and Commit messages for closure. Push the first substantive Commit and immediately open a Draft.
   If already pushed, check for an existing PR before completing any missing action.
   Do not wait for complete implementation, Review or smoke.
4. If creation fails or the result is unclear, repeat `find-pr`. Match the Repo, source and Target.
   For a matching open Draft, continue below.
   For a Ready, closed, merged or retargeted PR, [recover the delivery](delivery-recovery.md). Do not retry creation.
   If identity or state is unclear, pause Draft actions and investigate. Do not infer absence.
   Retry creation once only after confirming absence.
   If lookup or retry fails, report the known remote state and remaining work. Never duplicate the Commit.
5. Once the Draft exists, check the actual title, body, Commit messages and closure links.
   Post any pending no-Issue Design unchanged in its own Comment with the original evidence. No new approval is necessary.
   Start the [Delivery Context](delivery-context.md#maintain-the-delivery-context). Cite the effective decisions.
   Maintain both PR records as work proceeds. Append further work to this Branch.
   For an existing Draft, skip creation. Apply the same checks and complete only missing writes.

## Check readiness

Apply all four conditions below to the actual candidate before each Ready. You can check them in any order.
If a condition or authorization is missing, keep the Draft. Explain the gap in the Context.
For each [Git Scope](git-scope.md#check-the-context) except `dirty`, require Clean only in the Worktree used for Check or Review.
Do not extend this requirement to Ready itself, development with `smart`, or structure checks during Init or Upgrade.

### 1. Review the candidate

Check acceptance, preserved behavior and affected facts.
Call [review](../intents/review.md) with the goal, criteria, effective Design, candidate scope, prior decisions and evidence.
Business changes require independent local CR. Include routine Fact checks in CR.
Neither author checks nor later IG can replace missing Review. Arrange independent coverage of any gap.

Decide on findings with reasons. Resolve blockers and [recheck](recheck.md) promised fixes, new risks and missing or invalid coverage.
Correct Design deviations. If the proposal must change, return to [formal Design](#settle-formal-design).
Fill test gaps. Send real diagnostics to [verification](verification.md#judge-the-result) for FAIL.
For CI or IG evidence, [identify its source and candidate](ig-review.md#identify-the-source-of-a-result) before using it.
Record Review coverage and decisions in the Context.

### 2. Verify the candidate

Call [verify](../intents/verify.md) for the [stage before Ready](test-selection.md#verify-before-ready).
Trace actual callers and dependencies even across undeclared Module boundaries. Verification and Review can differ in scope.

- Obtain local `smoke` PASS for affected Modules. Use applicable Repo checks where a Module lacks an entry.
  Use existing Module capabilities even with a Repo placeholder. Results for other Modules alone are insufficient.
- Complete and pass required `build`, `lint` and `quick` checks that smoke missed.
  Disclose genuine missing or inapplicable capabilities and their impact. Continue without counting them as PASS.
- [Judge project CI](test-selection.md#judge-project-ci) separately. Its full-repository smoke and local results cannot substitute for each other.
  Respect project timing. If CI starts after Ready, report it as unrun. Do not require new local Coverage for CI thresholds.
- [Handle failures](verification.md#handle-failures), including known CI failures.
  Only explicit Owner acceptance permits proceeding with an unresolved failure. Retain FAIL and honor mandatory conditions.

Put the [verification handoff](test-selection.md#hand-over-results) in the Context.

### 3. Squash once

Before any rewrite, compare the [complete timeline](pr-observe.md#read-feedback-and-events), Delivery Context and actual Git history.
Check `ready_for_review`, `convert_to_draft` and `head_ref_force_pushed`.
Conversion to Draft proves prior Ready even without a Ready event. A forced update alone does not prove Squash.

- If ever Ready or already squashed, append only, even after a return to Draft.
- If evidence conflicts or is incomplete, pause and obtain the missing facts first. Never infer eligibility from Draft status alone.
- If the PR was never Ready and no Squash occurred, use [Squash once before the first Ready](github-flow.md#squash-once-before-the-first-ready).
  Preserve Merge Commits and their ancestors, shared history and others' work.
  With fewer than two eligible Commits, skip Squash and continue.
  Otherwise run `squash-range` first. If the trees match, follow the history checks there.
  For matching trees, keep the Draft and report any unresolved history risk to the Owner.
  Only if that history is safe to keep, record why you skipped Squash and continue the remaining Ready checks.

For different trees, check the proposed message for closure. Verify the remote tip and ownership, including any collaborator updates.
For unpublished changes only, use ordinary Push after Squash.
To rewrite pushed history, satisfy all six conditions in the linked procedure before rewriting.
Use the exact freshly verified remote tip as the lease. Never use a tracking ref as the expectation.

If only explicit authorization is missing, ask the project authority or Owner for it. Reuse existing authorization if applicable.
For policy or permission blocks, ask the Owner for a compliant remedy.
In either case, keep the Draft. Explain the specific missing condition and recheck after resolution. Do not bypass required Squash or change policy.
On concurrent change or lease rejection, stop writes. Preserve both histories and report the difference. Never refresh the lease to retry.

If Push is uncertain, check the remote tip before further writes.
After a successful update, promptly record Squash in the Context. Distinguish local completion from confirmed Push.
[Reassess Review](recheck.md#assess-candidate-changes) and [local verification](test-selection.md#reuse-local-results) by impact.
Reuse applicable conclusions for history-only changes.

### 4. Check the PR and mark it Ready

1. Use `view` again. Confirm the original open Draft, source Repo and Branch, Target and actual remote `headRefOid`.
   Investigate unexpected changes before proceeding. Protect other contributors' work.
   If the Target advances, [assess integration](github-flow.md#integrate-target-changes), including new callers even without conflicts.
2. [Compare local work with the candidate](test-selection.md#compare-the-worktree-with-the-candidate).
   Commit and Push all intended changes and required fixes. Uncommitted or unpushed fixes cannot prove the remote Head works.
   After any Push, reread the PR. Confirm Review and verification still apply to its remote Head.
   Cover affected parts and gaps after any change.
3. [Recheck closure](delivery-context.md#prevent-unintended-issue-closure), including the current remote title, manual links and the actual Squash message.
   Confirm Ready authorization. If it is missing, report results and wait for that decision.
4. When all conditions hold, immediately run [ready](github-flow.md#ready-and-merge).
   The command cannot bind the Head. Read back `view` and report any change of Head or Target. Reassess changed facts.

If the request fails, times out or returns an unclear result, recheck the original PR.
Compare its state, timeline, Context and Git history again.
If already Ready, do not repeat the action. If still Draft, determine whether it was ever Ready.
Resolve uncertainty first. Repeat the readiness checks and perform only missing actions. Never repeat a completed Squash.
Record confirmed Ready in the Context.

## Continue after Ready

Within authorization, [follow the PR](pr-watch.md) through rework, merge, synchronization and cleanup.
If follow-up lacks authorization, report the PR link, status, remaining acceptance criteria and open items.
Identify [who manages the merge](github-flow.md#ready-and-merge). Explain what authorization is missing and stop.
