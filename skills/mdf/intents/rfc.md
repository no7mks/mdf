# Clarify a requirement

Read the [requirement Reference](../references/requirement.md).
Check the input and the caller's authorization. If another route fits, explain why. Let the caller choose.
If the caller chooses another route, hand off within scope and stop the RFC.
With `--yolo`, you may investigate, arrange Review, respond, and revise autonomously within that authorization.
The same human decisions apply in both modes.

## Investigate

1. Read the relevant [project files](../references/project.md) and existing discussions.
   Use the project `language` for human-readable materials. The default is `zh-CN`.
2. Identify affected users and callers. Check actual behavior and dependencies.
   Treat Module `depends_on` and `docs` as leads. Resolve factual questions from evidence.
3. Explain contradictions, impact, options, and your recommendation. Refer major trade-offs to the Owner.
4. For discussion only, report your findings and stop. Do not open an Issue or start implementation.

If a choice poses major contract, data, security, or operational risk, consult [formal Design](../references/design.md).
Do the same if the Owner requests a formal Design. You can start that work during the RFC.

## Draft and review

Within authorization, reuse or create the corresponding GitHub Issue.
Keep the draft, independent Review, responses, revisions, and complete FINAL in Comments on that Issue.
Use the [version and recovery rules](../references/decision-versions.md) for existing decisions and writes.

1. Post a draft that covers the following points.
   - Current behavior, evidence, target users, and affected callers
   - Conflicts, impact, alternatives, and recommendation
   - Behavior to change and behavior to preserve
   - Non-goals and key constraints
   - Observable success and failure outcomes
   - Open questions, separate from confirmed choices
2. Obtain an [independent requirement Review](../guidelines/requirement-design-review.md).
3. As lead author, respond to each finding. Describe the change you made or explain why you declined it.
   Refer substantive disagreements to the Owner.
4. For material revisions, post a complete new draft. Obtain another Review of the affected content.
   Respond to the findings. Do not repeat a Review just to reach a round count.

## Confirm and publish

1. Present the proposed final text. Verify explicit confirmation of that version by a person with authority.
   Advance instructions such as “go ahead after discussion,” a favorable Review, and silence cannot substitute for confirmation.
   If confirmation is missing, report the open decision and stop before publication.
2. After confirmation, publish the complete FINAL in a separate Issue Comment.
   Include the scope, acceptance criteria, and any versions and parts it replaces.
   Identify who confirmed which version and content, and where. Cite accessible evidence or summarize the necessary facts.
   Keep private conversations private.
3. Verify publication. If it fails, follow the recovery rules. Do not hand off the unpublished FINAL for implementation.
4. Check implementation authorization separately. If it is missing, report the FINAL and the missing authorization.
   Stop without changing the implementation. Otherwise, [hand off](../references/requirement.md#hand-off) only the authorized scope.
