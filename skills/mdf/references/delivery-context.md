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
3. If a write times out, find the original Comment and check its contents before retrying.
   If several Contexts exist, preserve all of them and report the conflict. Do not select by date or create another.
4. If you cannot write, retain the evidence and report pending updates. Complete them when access returns.
   A write failure alone does not invalidate verifiable results. Pause actions that depend on missing evidence.

## Prevent unintended Issue closure

For partial delivery, use ordinary references such as `Refs #42`.
Allow automatic closure only if the whole requirement will be satisfied and project rules and authorization permit it.
Check each part's actual effect on the current Target, any Revert, the proposed change and outstanding acceptance criteria.
PR order, a merged Head or a closed Issue alone cannot establish completion.
If you cannot confirm completion, remove the closure risk. Report remaining work if the Issue closed in error.

Check each proposed Commit message, including the Squash message, before writing it.
Before creation, check the proposed PR body and all local Commit messages for closure.
An ordinary PR title alone does not block delivery.
As soon as the PR exists and before **every** transition to Ready, check the following on the actual PR.

1. Read the current body with `view`. Inspect [messages and closure links](pr-observe.md#check-issue-closure).
   Check every Commit subject and body, including the Squash message.
   At the 250-Commit limit, use `local-messages` for the full verified range.
2. Look for `close`, `fix` and `resolve` and their inflections followed by Issue references.
   Include case variants, optional colons and cross-repository references.
   Ordinary references and subjects such as `fix: handle empty input` alone do not block delivery.
3. Check `closing` for automatic closure, including links added manually in the interface.
   An empty list cannot exclude closing keywords in Commits. Check even on a non-default Target.
   `closing` omits pagination details. If the list is truncated or coverage is uncertain, verify all links before Ready.
   Follow GraphQL `pageInfo` through the last page or use an independent, complete source.

Correct risks within authorization. Repeat the checks after each correction.

- Replace closing keywords with ordinary references in proposed text or with `edit-body` for an existing body.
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

If risk remains or you cannot rule it out, keep the Draft and report to the Owner.
This also applies to external merges.
If the PR is already Ready, warn the Owner immediately that an external merge can happen at any time.
Correct the risk within authorization. Do not initiate a merge.
