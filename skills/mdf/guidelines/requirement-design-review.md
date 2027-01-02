# Independent requirement Review and Design Review

## Arrange an independent Review

As lead author or lead Agent, provide the exact proposal, questions, and prior conclusions that still apply.
Choose a Reviewer who did not help write the material. Self-review cannot substitute for independent Review.
If no Reviewer is available, identify the gap. Hand it to another independent session or a person.
Wait for the missing Review before requesting confirmation.

Neither Review requires a Git Scope or a clean Worktree.
A favorable Review grants neither human confirmation nor implementation authorization.

## Check the proposal

As Reviewer, check the evidence against [project rules](../references/project.md) and actual behavior yourself.
Use the relevant questions below. Do not rewrite the proposal or decide for the author or Owner.

### Requirement

- Does the evidence support the description of current behavior?
- Which users, callers, dependencies, or constraints did the draft miss?
- Do requirements conflict with each other or with existing commitments?
- What counterexample would invalidate the proposed behavior?
- Would a rule block legitimate use?
- Can a reader observe and verify both success and failure, including behavior to preserve?
- Does the draft present open questions as decisions? Did it miss a major risk?

### Design

- Can this proposal meet the acceptance criteria and preserve required behavior?
- Which risks, counterexamples, or affected callers did it miss?
- Do the assumptions hold? Does the evidence justify the trade-offs?
- Could a feasible alternative avoid a failure or reduce its impact?
- Are the failure consequences credible? Can the team verify the outcome and recover as described?
- Does the proposal silently change a requirement or exceed authorization?
- Are the scope and the parts of earlier decisions it replaces clear?

## Report and follow up

Report what you checked, what remains unchecked, your conclusion, and the evidence.
Link each finding to specific content and its impact. Separate demonstrated problems, hypotheses, and suggestions.
Preferences alone do not block progress.

The lead author answers each requirement finding. The lead Agent answers Design findings and explains each decision.
Refer major trade-offs and substantive disagreements to the Owner.
On another Review, check affected content, promised changes, and omissions. Reuse conclusions that still hold.
For reuse, follow [Recheck a change](../references/recheck.md). For splitting or challenging assumptions, use [Review shards](../references/review-shards.md).
A proposal alone requires no Git Scope.
