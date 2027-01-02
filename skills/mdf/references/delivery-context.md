# PR body and Delivery Context

Use the project language for both records. The default is `zh-CN`.
The lead Agent maintains them within authorization. Neither record replaces a FINAL, a formal Design or human confirmation.

## Write the PR body

Explain the motivation, visible changes, scope, limits, acceptance checks and important results to date.
Use the project template if available. Link the applicable Issues and related PRs.
If several PRs share an Issue, identify this PR's part, dependencies and remaining acceptance criteria.
Do not claim completion for another PR. Let readers understand the change without reading a run history.

When scope or conclusions change, correct misleading text.
Use [view](pr-observe.md#identify-the-candidate) to reread the body first. Preserve contributions from others.
Check the complete text in `BODY_FILE` for unintended closure before writing. Verify the result.

```sh
# cmd: edit-body
gh pr edit "$PR" -R "$REPO" --body-file "$BODY_FILE"
```

## Maintain the Delivery Context

Start one separate Delivery Context Comment when the Draft opens.
Update it in place as plans, progress, decisions, blockers or completion change.
Use natural language. For example, use `Delivery Context` as the heading.

- State the goal, acceptance criteria and limits of authorization.
  Link the [effective decisions](decision-versions.md#find-the-effective-decision), including the applicable FINAL and formal Design.
- Summarize the plan, completed work and next actions. Say whether the branch Squash ran or why it did not.
- Describe Review and verification separately. For each, identify the behaviors covered, new work, reused results and grounds for reuse.
  Give conclusions, evidence, gaps and next checks.
- Preserve decision premises and reasons, promised fixes and unresolved risks.
  Condense finished work. Link supporting records. Omit full logs and routine polls.

> We cover export headers only. The access check belongs to a separate PR.
> CR confirmed the corrected header and reused the parser review because the input contract stayed the same.
> Local smoke passed for export. We reused the unaffected import tests from the previous run.
> The caller authorized local changes and Push. Only one Commit qualifies. We still need Ready authorization.

Use the [Comment commands](decision-versions.md#github-examples) with the PR number.

1. Read all Comment pages. Create a Comment only after you confirm that no Context exists.
2. Before each edit, reread the same Comment by ID. Incorporate intervening updates. Edit by ID and verify the result.
   Never edit the last Comment by position.
3. If the Context is missing, stale, duplicated or uncertain after a write, [recover it](#recover-the-delivery-context).

## Recover the Delivery Context

Use the [Comment commands](decision-versions.md#github-examples). Read all pages before creating a replacement or retrying an uncertain write.
Find the original by ID or content. Compare it with Git, reports and discussions.
Update the original in place. Only after confirming its absence, reconstruct one Context and identify gaps.

If several Comments serve as the Context:

1. Read each in full. Select one to maintain based on content, existing links and edit access.
   Never select by date alone.
2. Combine verified information from all copies. Preserve collaborators' evidence, decision premises, promised fixes and open items.
   Check conflicts against original evidence. Mark unresolved points for investigation. Pause actions that depend on them.
3. Reread the Comments before editing. Incorporate concurrent changes. Write and verify the combined Context first.
4. Add a link to it at the top of each duplicate. Keep the original text.
   If you cannot edit a duplicate, identify both Comments in the effective Context or another writable location.
5. Maintain only the effective Context. Follow the links on recovery. Incorporate any later contributions to the duplicates.

If you cannot write, give the caller the verified facts and pending updates. Complete the updates when access returns.
Formatting or temporary write failures alone do not invalidate verifiable results.

## Prevent unintended Issue closure

**After Ready or during Watch, warn the Owner as soon as you identify any unintended closure risk.**
Say that an external merge can happen at any time. Mention active auto-merge if known.
Warn first, before further checks, pagination or correction. Do not initiate a merge.
Ordinary references alone require no warning and do not block delivery.

For partial delivery, use ordinary references such as `Refs #42`.
Allow automatic closure only if the whole requirement will be satisfied and project rules and authorization permit it.
Check each part's actual effect on the current Target, any Revert, the proposed change and outstanding acceptance criteria.
PR order, a merged Head or a closed Issue alone cannot establish completion.
If you cannot confirm completion, remove the closure risk. Report remaining work if the Issue closed in error.

Check each proposed Commit message, including the Squash message, before writing it.
Before creation, check the proposed PR title, body and all local Commit messages for closure.
GitHub can copy the title into the Merge Commit message. That message can close an Issue on the default Branch.
Check the actual PR at creation, before **every** transition to Ready, throughout Watch and immediately before initiating a merge.
Reassess existing links when acceptance changes or another part loses its effect.

Complete all [closure checks](pr-observe.md#check-issue-closure), even after a warning and on a non-default Target.

1. Check `closing` first, including links added manually in the interface.
   `closing` omits pagination details. If the list is truncated or coverage is uncertain, verify all links.
   Follow GraphQL `pageInfo` through the last page or use an independent, complete source.
2. Even if the list is empty, read the current remote PR title and body with `view`.
   Check every Commit subject and body, including the Squash message.
   At the 250-Commit limit, use `local-messages` for the full verified range.
3. In the title, body and messages, look for `close`, `fix` and `resolve` and their inflections followed by Issue references.
   Include case variants, optional colons and cross-repository references.
   Titles and subjects such as `fix: handle empty input` alone do not block delivery.

Correct risks within authorization. After each correction, reread the PR and repeat all checks.

- Replace unintended closing statements with ordinary references before creation.
- For an existing PR, correct the title with `gh pr edit "$PR" -R "$REPO" --title "$TITLE"`.
  Use `edit-body` for the body.
- For existing Commits, use a safe message in the [one permitted Squash](github-flow.md#squash-once-before-the-first-ready)
  only if it covers those Commits and all its conditions hold.
  Otherwise report the unresolved risk. Never amend, rebase or add another rewrite.
- For a manual link, remove only that link in the Development sidebar of the PR or Issue.
  Alternatively, verify the Issue `id` from `closing` and the PR `id` below. Use those node IDs as `ISSUE_ID` and `PR_ID`.
  If the mutation is unavailable, use the sidebar. Body keywords require a body edit.

```sh
# cmd: pr-id
gh pr view "$PR" -R "$REPO" --json id
```

```sh
# cmd: unlink
gh api graphql -f issue="$ISSUE_ID" -f pr="$PR_ID" \
  -f query='mutation($issue:ID!,$pr:ID!){removeCloseIssueReferences(input:{issueId:$issue,pullRequestIds:[$pr]}){clientMutationId}}'
```

Record the risk and outcome in the Context. Avoid duplicate warnings for an unchanged risk.
If risk remains or you cannot rule it out, do not mark the PR Ready.
If the PR is still a Draft, keep it there. Block any merge by MDF.
Report the blocker to the Owner unless already reported. This also applies to external merges.
After the first Ready, never rewrite a Commit to remove a closing keyword.
If the Issue closes before correction, check the whole requirement below.

## Close a completed Issue

After inclusion, report remaining acceptance work even if there is no Issue.
For each related Issue, verify its Repo, number, type and current state with the [Issue commands](decision-versions.md#github-examples).

1. Read all acceptance criteria in the [effective FINAL](decision-versions.md#find-the-effective-decision).
   For `adhoc` or `fix` without a FINAL, use the verified requirements for that Issue.
2. Locate each part through the Issue, PR bodies and Contexts.
   Use [timeline](pr-observe.md#read-feedback-and-events) with the Issue number to find cross-references. Treat them as leads.
3. For each contributing PR, [verify inclusion](github-flow.md#verify-inclusion) on the correct Target.
   Inspect subsequent [history and net changes](git-scope.md#report-net-changes-and-history-separately), PR references and actual behavior at `T`.
   A Revert preserves ancestry. Check partial or unnamed reversals, regressions and later restorations.
4. Account for undelivered parts, missing evidence and known defects. Reuse applicable evidence.

Only if the whole requirement holds, check project rules, authorization and actual permissions for closure.
Use existing verified authority without asking again. Do not infer Issue authority from `--yolo` alone.
If permitted, close the open Issue. Otherwise report that it qualifies for closure.

If acceptance is incomplete or uncertain, keep the Issue open. Report what remains.
For accidental closure, reopen within project rules, authorization and permissions. Otherwise ask the Owner to intervene.
Respect deliberate closure for other reasons. Report any discrepancy.

Set `REPO` and `ISSUE` for the verified Issue. Reread after each operation and before any retry.

```sh
# cmd: close-issue
gh issue close "$ISSUE" -R "$REPO" --reason completed
```

```sh
# cmd: reopen-issue
gh issue reopen "$ISSUE" -R "$REPO"
```
