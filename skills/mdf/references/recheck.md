# Recheck a change

## Restore the earlier Review

As the lead Agent, give the independent Reviewer the following information from existing materials.

- What the earlier Review covered and what remains unchecked
- Earlier decisions, their evidence and the assumptions behind them
- Promised fixes and other commitments for this round
- Changes since that Review

Use plain language. You may query the current SHA to identify a candidate.
Do not require saved SHAs, trees, digests or equivalent proof for Review or verification.

## Choose what to recheck

As the independent Reviewer, reconstruct the earlier coverage, decisions and commitments.
Use the changes and their actual impact to determine the scope.

1. Verify the promised fixes.
2. Check for problems that this round introduced or made worse.
3. Cover required work that earlier Reviewers missed or could not verify.
   Include missing shards and any scope where you cannot reconstruct coverage or the conclusion no longer holds.

Trace actual consumers, including those missing from declarations.
Two lines of text can affect only one message. Two lines that change a shared default can affect many callers.
Expand the Review as far as the effects reach.
Reuse conclusions wherever the evidence still applies. Do not dispatch unrelated shards again.

## Assess candidate changes

As the Reviewer, compare the reviewed work with the actual candidate.
If you know the earlier Commit, use `against` in the [Git Scope Reference](git-scope.md) to compare the two candidates.
Otherwise, use existing materials to identify differences. Investigate any remaining gaps.

For an ordinary PR, assess both the single Squash before first Ready and subsequent fixes by their impact.
A different Commit alone does not require a full Review.
If only history changed, reuse valid conclusions.
Leave the reuse of verification results to verification.

The delivery process decides whether to integrate the Target.
A Target advance alone requires neither integration nor a full Review.
After integration, check how conflict resolution affected behavior.
Even without text conflicts, check how new callers from the Target interact with the earlier changes.
The `branch` diff can omit those callers when the merge base advances.
Compare from the reviewed Commit or inspect the relevant Target changes separately.

## Reuse or reopen decisions

As the Reviewer, check the basis for each relevant decision.
As the lead Agent, keep a decision when all these conditions hold.

- The decision was within the decision maker's authority.
- It respects every requirement that permits no waiver.
- No new fact undermines its assumptions for this candidate.

A different Reviewer, new wording or a repeated finding alone provides no new evidence.
Even without code changes, a missed counterexample can invalidate an assumption.
Check new call paths, changes in applicable constraints and candidate differences.
If evidence overturns an assumption, identify it. Show the evidence and the affected paths.
Reconsider the affected finding. Never use a decision to hide a real diagnostic or a FAIL.

Distinguish commitments for this round from risks that the Owner explicitly accepted for later action.
For example, if the only commitment was to document a blocking call's limits, verify that clarification.
If the use stays within those limits, keep the original risk open for follow-up.
Do not mark it fixed or waived. Assess any new caller separately before applying the earlier decision.

## End the Review

As the lead Agent, resolve disputes within your authority even when no new facts emerge.
Refer substantive disagreements to the Owner.
Do not substitute repeated assignments for a decision. Never assume that silence resolves an open issue.
Do not turn new suggestions into additional mandatory work.

End this round when all these conditions hold.

- Independent Reviewers covered the required scope.
- They verified the promised fixes.
- You explained how you handled each relevant finding.
- No unresolved blocker remains.

Tell the caller whether the Review is complete or what blocks it.
Completion cannot replace verification or decisions that people must make.
