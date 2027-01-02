# Independent Review

Use this Intent for a standalone request or a Review during delivery.
If IG calls this Intent, follow [Independent Review for IG](../references/ig-review.md) as a standalone request.
A standalone Review grants no permission to modify, merge or release anything.
If the caller requests only Test or Fact Review, answer only that question.
Do not claim a complete business CR on that basis.
For a standalone Fact request, release facts or a Full Fact Review, use [Maintain and check facts](../references/fact.md).

## Prepare the request

Before requesting Review, the author must [maintain the affected facts](../references/fact.md).

As the lead Agent, obtain independent local CR for every business change.
This includes `adhoc`, ports and rework, even with `--yolo`.
For a port, include adaptations on the destination line.
For an ordinary PR, complete the required local Review before you first mark it Ready.
If earlier results or decisions exist, use [Recheck a change](../references/recheck.md) to prepare the request.

1. Identify the subject, questions, reusable conclusions and open points.
2. Select an independent Reviewer who did not write any of the content under review.
3. From the start, share the goal, acceptance criteria, applicable rules, effective Design, prior decisions and evidence.

If no independent Reviewer is available, explain which scope lacks Review.
Hand it to another independent session or a human Reviewer.
If necessary, ask the Owner to arrange the Review. Do not retry indefinitely.
Neither the author's own checks nor a later IG run can replace required local CR.
Until the gap is closed, stop before any step that depends on that Review.
This includes marking an ordinary PR Ready.

## Determine the scope

As the independent Reviewer, examine the actual content yourself.
Give your opinion without editing the subject or deciding for the lead Agent.
Apply the [Review Guideline](../guidelines/review.md) and the relevant project rules in `AGENTS.md`, `PROJECT.md` and their links.
For material conflicts, follow the general Guideline.

If you need PR data, use [read-only PR observation](../references/pr-observe.md) to identify the candidate and read the evidence.
For a Git Scope, use the [Git Scope Reference](../references/git-scope.md).
Git determines the range only. State the actual baseline and endpoint, or identify the Worktree under review.

- For any Git Scope except `dirty`, use `scope-status` to check only the Worktree under review.
  Require a clean result. Ignored files and changes in other Worktrees do not count.
  If the check fails or shows changes, stop. Report the problem to the caller.
  Do not stash, clean up or switch to `dirty` on your own.
- Do not require a clean Worktree for `smart`, structure checks during Init or Upgrade, or a proposal discussion alone.
- If a required baseline is unclear, missing or ambiguous, stop. Ask the caller to resolve it.
  Never substitute another baseline or report a failed comparison as empty.
  If the comparison succeeds with no differences, report an empty diff.
  For an endpoint other than `HEAD`, use `read-file` to read from its tree.

For `dirty`, examine the staged and unstaged diffs separately, including deletions.
Check both layers even when one reverses the other.
The `untracked` command lists paths only. Read the contents of each non-ignored untracked file.
Limit your conclusions to what you actually examined at that time.

After the author commits the changes, compare the actual delivery candidate with the work you reviewed.
Reuse conclusions that still hold. Check differences and omissions, including earlier commits outside the `dirty` scope.
To assess candidate changes and determine when to stop, follow [Recheck a change](../references/recheck.md).

## Examine the impact

As the Reviewer, start with the relevant Modules, diff and actual dependencies.
Trace the effects to callers, data, tests and documentation, even across Module boundaries.
For Module or capability declarations, read the [project Reference](../references/project.md).
Use `paths`, `depends_on` and `docs` as clues. Never exclude a consumer because a declaration omits it.
Even a one-line change to a shared default can affect many callers.

For any change, report deviations from the effective Design. Design approval does not excuse implementation errors.
If the confirmed Design must change, refer it back to the [Design process](../references/design.md).

**Report real diagnostics immediately.** During CR, report any actual Notice, Deprecation, Warning or Error in existing evidence, including third-party diagnostics.
Notify the lead Agent or caller immediately. The lead Agent must send the evidence to [verification](../references/verification.md#judge-the-result) for a FAIL result.
Do not wait for Test Review. Neither exit code zero nor a prior decision overrides the failure.
Text such as `0 warnings` alone is no diagnostic.

The top-level independent Reviewer owns the overall opinion.
If you can complete the Review directly, do so.
To split a large Review or challenge a disputed assumption, follow [Review shards](../references/review-shards.md).

## Report results

As the Reviewer, state what you checked, what remains unchecked, your conclusions and their basis.
Reviews and verification can differ in scope. Claim only the coverage each achieved.

- For each finding, cite a specific location or fact.
- Give the applicable requirement, triggering path, verifiable evidence and impact.
- Separate confirmed defects, open hypotheses and suggestions.
- If you did not run a reproduction, say so. A clear static counterexample can establish a defect.
  Never invent measurements or execution results.

For a standalone request, return the results to the caller for any further decisions.

## Decide on findings

To assess IG reports or identify the subject of an external result, use [Independent Review for IG](../references/ig-review.md).

As the lead Agent, consolidate duplicate findings. Judge each by its evidence and consequences.
Explain why you require a fix, reject a finding, defer it within your authority or need more evidence.
Refer substantive disagreements, changes of goal and trade-offs outside your authority to the Owner.
Do not settle disputes by vote or repeated submission to different Reviewers.

Never defer the following issues on your own to let delivery proceed.

- A reachable functional error or contract violation
- Evidence of a security risk, unauthorized access or data corruption
- Fabricated results or concealed failures
- A violation of a requirement that permits no waiver
- A gap in required Review

For missing Review, obtain independent coverage of the gap before proceeding.
For the other problems, check whether the Owner explicitly accepted a waivable risk for later action.
If so, follow that decision only within its scope. Otherwise, require a fix and an independent recheck in this round.
On recheck, use [Recheck a change](../references/recheck.md) to decide whether earlier decisions still apply.
Ask the Owner to decide on risks beyond your authority.
Respect requirements that permit no waiver. Even after risk acceptance, keep failures visible as FAIL.

For other findings, distinguish the following cases.

- For a hypothesis, state the uncertainty and what to check.
  If it concerns required acceptance criteria or specific evidence suggests serious risk, investigate before deciding.
- For low-impact robustness or maintenance issues, consider the acceptance criteria and mandatory constraints.
  If neither is affected, you may defer the work within your authority. Explain why.
  Keep the risk open. Do not mark it fixed or waived.
- Unsupported speculation and style preferences do not block delivery.
  During recheck, do not expand mandatory work with new suggestions.
  For example, after you verify a contract fix, end the Review if only naming preferences remain.

## Hand over the record

As the lead Agent, use existing materials and plain language to verify candidate differences and the basis for decisions.
Give the caller the actual coverage, decisions and reasons, unresolved issues and next actions.

- For an ordinary PR, the lead Agent records this information in the [Delivery Context](../references/delivery-context.md#maintain-the-delivery-context).
- For a maintenance line without a PR, use the existing Issue and release materials.
  If there is no Issue, use retrievable communications or release materials suitable for engineering handoff.

Keep the Review and decisions traceable. If you cannot reconstruct them, recheck the missing parts before relying on them.
Do not require a new Issue, PR, ledger, persistent checklist or mandatory fields for this record.
