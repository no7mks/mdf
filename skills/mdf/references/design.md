# Formal Design

## Decide when to use a formal Design

If the Owner requests a formal Design, provide one.
If a choice creates major external contract, data, security, or operational risk, require a formal Design.
Assess consequences and recoverability. Consider these examples.

- Breaking an API or file format that callers rely on
- Changing a tenant isolation boundary
- Migrating data irreversibly
- Switching several services together with no reliable way to roll back

Apply this rule to all routes, including `adhoc`, `fix`, and Hotfixes on `support`.
Neither `--yolo` nor `--quick` waives it.
Module boundaries, line counts, and file types alone do not trigger a formal Design.
With clear constraints and manageable risk, the Agent can choose internal structure, local algorithms, and test details.

## Check before acting

You can start a Design during the RFC. Before the related high-risk action, complete independent Design Review and Owner confirmation.
If either is missing, identify the gap. Do not take the risk first and seek approval later.

Use the [effective version](decision-versions.md) if its independent Review, Owner confirmation, scope, and assumptions still hold.
A change of Agent, PR, or delivery phase alone needs no new approval.

If you discover risk during delivery, take these steps even after a Commit or Draft PR.

1. Preserve completed work. Explain the new evidence, impact, and any earlier gap.
2. Pause dependent actions, including affected high-risk changes, Ready, Merge, or publication.
   Investigation and unrelated authorized work can continue.
3. If the requirement also changes, apply the [requirement change rules](requirement.md#handle-requirement-changes).
4. Review and confirm the affected choices as described below. Check existing work for necessary corrections before resuming.

## Prepare and confirm the proposal

1. Explain the applicable requirements and assumptions to the Owner.
   Describe the trade-offs, reasons for the choice, affected callers, and consequences of failure.
   Explain how to verify the result and how to recover where possible.
2. Obtain an [independent Design Review](../guidelines/requirement-design-review.md).
   A requirement Review does not cover this decision.
3. As lead Agent, respond to the findings. Explain your decisions. Refer substantive disagreements to the Owner.
   After a material revision, obtain another Review of affected choices.
4. Obtain the Owner's confirmation of the specific proposal. Requirement confirmation alone cannot substitute for this decision.

## Record the formal Design

Include the scope, proposal, independent Review conclusion, and evidence of Owner confirmation.
Make it possible to verify who confirmed what and where.
Follow the [version and recovery rules](decision-versions.md) for replacements and failed writes.
Neither the PR body nor the Delivery Context can replace a formal Design.

### With an Issue

Post a separate Issue Comment, even on `support` without a PR.
Several PRs can cite the same version. Identify the part each PR covers.

### Without an Issue, with a current or future PR

If a PR exists, post a separate PR Comment. Cite that Comment.

If no PR exists yet, for example during `adhoc`, use the existing discussion for independent Review and Owner confirmation.
Keep the confirmed content and evidence accessible. You can then implement within authorization, including the first substantive Commit.
Never create an empty Commit to obtain a PR.

After the first substantive push and [Draft PR creation](github-flow.md#commit-and-open-a-draft), post the confirmed Design in a separate PR Comment.
Include the original confirmation evidence. Cite the Comment. Do not change the proposal or seek approval again.
If authorization covers local work only, keep the records and report publication as pending.

### On `support` without an Issue or PR

Use accessible communication or existing release materials suitable for engineering handoff.
Keep the effective Design, assumptions, replacement history, and confirmation evidence accessible to the next person.
If evidence is missing, pause dependent actions and recheck the original records.
If no accessible record is available, report the gap. Ask the Owner how to hand off.
Do not create an Issue, PR, or separate ledger for this purpose.
Keep internal Review proceedings out of business-facing `CHANGELOG.md` and offline HTML.

## Reuse across branches

Before porting a change, check the original Design against compatibility and recovery assumptions on the target branch.
If it still applies, cite the original confirmation record.
If a difference affects the decision, obtain independent Review and Owner confirmation of the affected choices again.
Even with `--quick`, retain the required CR and verification of the port itself.
